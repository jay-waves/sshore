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

inline void start_frame(str &bytes, u8 kind, u32 id = 0) {
    bytes.resize(header_size);
    bytes[prefix_size] = char(kind);
    store_uint(bytes.data() + prefix_size + 1, id);
}

inline void finish_frame(str &bytes) {
    store_uint(bytes.data(), u32(bytes.size() - prefix_size));
}

// Only explicit wire widths are supported. Never serialize aggregate padding.
template<class T>
concept integer = std::same_as<T, u8> || std::same_as<T, u32> || std::same_as<T, u64>;

template<class T, class F>
constexpr void visit_fields(T &value, F visit) {
    // For conditional layouts the same visit reads or writes each discriminator first.
    using M = std::remove_cv_t<T>;
    if constexpr (std::same_as<M, msg::open>) {
        visit(value.flags);
        visit(value.mode);
        visit(value.path);
        if (value.flags & prefetch) visit(value.release);
    } else if constexpr (std::same_as<M, msg::setattr>) {
        visit(value.options);
        if (value.options & update::handle) visit(value.handle);
        else visit(value.path);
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
    template<integer T> T peek() const { return reader(*this).number<T>(); }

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
} // namespace ssho::sfs
