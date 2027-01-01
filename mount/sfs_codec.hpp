#pragma once

#include "sfs.hpp"
#include "byte_order.hpp"
#include "snappy_frame.hpp"
#include <boost/pfr/core.hpp>
#include <stdexcept>
#include <type_traits>

namespace ssho::sfs {
inline constexpr usize prefix_size = sizeof(u32);
inline constexpr usize routing_size = sizeof(u8) + sizeof(u32);
inline constexpr usize header_size = prefix_size + routing_size;

inline void start_frame(str &bytes, u8 kind) {
    bytes.resize(header_size);
    bytes[prefix_size] = char(kind);
}

inline void finish_frame(str &bytes, u32 id) {
    store_uint(bytes.data() + prefix_size + 1, id);
    store_uint(bytes.data(), u32(bytes.size() - prefix_size));
}

// Only explicit wire widths are supported. Never serialize aggregate padding.
template<class T>
concept integer = std::same_as<T, u8> || std::same_as<T, u32> || std::same_as<T, u64>;

template<class T, class F>
constexpr void visit_fields(T &value, F visit) {
    // For conditional layouts the same visit reads or writes each discriminator first.
    using M = std::remove_cv_t<T>;
    if constexpr (std::same_as<M, msg::openat>) {
        visit(value.base);
        visit(value.newfid);
        visit(value.flags);
        visit(value.mode);
        visit(value.path);
        if (value.flags & prefetch) visit(value.release);
    } else if constexpr (std::same_as<M, msg::setattr>) {
        visit(value.base);
        visit(value.path);
        visit(value.options);
        visit(value.flags);
        if (value.flags & attr_size) visit(value.size);
        if (value.flags & attr_mode) visit(value.mode);
        if (value.flags & attr_times) {
            visit(value.atime);
            visit(value.mtime);
        }
    } else {
        boost::pfr::for_each_field(value, visit);
    }
}

// Compute the exact reservation from the same fields used by the encoder.
constexpr usize wire_size(const auto &message) {
    usize size{};
    visit_fields(message, [&](const auto &field) {
        using T = std::remove_cvref_t<decltype(field)>;
        if constexpr (integer<T>) size += sizeof(T);
        else if constexpr (std::same_as<T, block>) size += sizeof(u32) + field.bytes.size();
        else if constexpr (std::same_as<T, str_view>) size += sizeof(u32) + field.size();
        else size += wire_size(field);
    });
    return size;
}

inline void encode(str &out, integer auto value) {
    value = byte_order<std::endian::big>(value);
    out.append(reinterpret_cast<const char *>(&value), sizeof value);
}

inline void encode(str &out, block data) {
    auto value = data.bytes;
    if (value.size() > max_frame || out.size() > max_frame - value.size())
        throw std::length_error("shoreFS string too large");
    encode(out, u32(value.size()) | (data.compressed ? snappy_flag : 0));
    out.append(value);
}

inline void encode(str &out, str_view value) { encode(out, block{value, false}); }

template<class T> requires std::is_class_v<T> && std::is_aggregate_v<T>
void encode(str &out, const T &message) {
    visit_fields(message, [&](const auto &field) { encode(out, field); });
}

template<auto invalid>
struct reader {
    str_view body;

    str_view take(usize n) {
        if (n > body.size()) invalid("truncated shoreFS frame");
        auto value = body.substr(0, n);
        body.remove_prefix(n);
        return value;
    }
    template<integer T = u32> T number() { return load_uint<T>(take(sizeof(T)).data()); }
    str_view string() { return take(number()); }

    template<class T> T read() {
        if constexpr (integer<T>) return number<T>();
        else if constexpr (std::same_as<T, str_view>) return string();
        else if constexpr (std::same_as<T, block>) {
            const auto length = number();
            return {take(length & ~snappy_flag), bool(length & snappy_flag)};
        } else {
            T value;
            visit_fields(value, [&]<class U>(U &field) { field = read<U>(); });
            return value;
        }
    }
    void finish() const {
        if (!body.empty()) invalid("trailing shoreFS data");
    }
    template<class T> T decode() {
        auto value = read<T>();
        finish();
        return value;
    }
};
// Replies borrow the receive buffer only for the duration of the callback.
[[noreturn]] inline void invalid_reply(const char *why) { throw std::runtime_error(why); }

struct response : reader<invalid_reply> {
    result kind;
    response(result kind, str_view body) : reader{body}, kind(kind) {}

    metadata attributes() {
        return read<metadata>();
    }
};

class request {
    str bytes;
public:
    template<class T> requires requires { T::opcode; }
    request(const T &message) {
        const auto size = header_size + wire_size(message);
        if (size > max_frame + prefix_size) throw std::length_error("shoreFS request too large");
        bytes.reserve(size);
        start_frame(bytes, u8(T::opcode));
        encode(bytes, message);
    }
    u32 tag() const { return load_uint<u32>(bytes.data() + prefix_size + 1); }
    op code() const { return op(u8(bytes[prefix_size])); }
    usize size() const { return bytes.size(); }
    str_view frame(u32 id) {
        finish_frame(bytes, id);
        return bytes;
    }
};

inline request negotiate(bool watch = false, bool compress = true, bool leases = false) {
    return msg::version{protocol, max_frame, u8(u8(watch) | (compress ? 2 : 0) | (leases ? 4 : 0))};
}

inline request read_at(u64 handle, u64 offset, u32 length) {
    if (length > transfer_block) throw std::length_error("mount read too large");
    return msg::read{handle, offset, length};
}
inline request write_at(u64 handle, u64 offset, str_view data, bool compressed = false) {
    if (data.size() > transfer_block) throw std::length_error("mount write too large");
    return msg::write{handle, offset, {data, compressed}};
}

} // namespace ssho::sfs
