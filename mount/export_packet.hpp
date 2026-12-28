#pragma once

#include "byte_order.hpp"
#include "export_platform.hpp"
#include "mount_link.hpp"
#include "mount_protocol.hpp"
#include "snappy_frame.hpp"
#include "export_request.hpp"
#include <bit>
#include <chrono>
#include <cstring>
#include <atomic>

namespace ssho::export_server {

struct input {
    str_view data;
    str_view take(size_t n) {
        if (n > data.size())
            throw failure{rpc::code::malformed};
        auto part = data.substr(0, n);
        data.remove_prefix(n);
        return part;
    }
    template<class T = u32> T number() {
        return load_uint<T>(take(sizeof(T)).data());
    }
    str_view string() { return take(number()); }
    void finish() const {
        if (!data.empty())
            throw failure{rpc::code::malformed};
    }
};

struct attribute_change {
    u32 flags, options, mode{}, atime{}, mtime{};
    u64 size{};

    explicit attribute_change(input in, u32 opts = 0) : flags(in.number()), options(opts) {
        const auto omit = options & (update::omit_access | update::omit_write);
        const auto protection = options & (update::protect | update::unprotect);
        if ((options & ~update::mask) || omit == (update::omit_access | update::omit_write) ||
            (omit && !(flags & rpc::attr_times)) ||
            ((options & update::shrink_only) &&
             (flags != rpc::attr_size || protection)) ||
            protection == (update::protect | update::unprotect) ||
            (protection && (flags & rpc::attr_mode)))
            throw failure{rpc::code::malformed};
        // Decode the entire packet before the first mutation.
        if (flags & ~(rpc::snapshot_fields))
            throw failure{rpc::code::unsupported};
        if (flags & rpc::attr_size) {
            size = in.number<u64>();
            if (size > INT64_MAX)
                throw failure{rpc::code::failure};
        }
        if (flags & rpc::attr_mode)
            mode = in.number() & 07777;
        if (flags & rpc::attr_times) {
            atime = in.number();
            mtime = in.number();
        }
        in.finish();
    }

};

struct counters {
    std::atomic<u64> requests{}, received{}, sent{}, errors{};
};

struct reply {
    bool error{};
    str data;
    // Reserve the frame prefix so a reply takes one stream write under the lock.
    static constexpr usize prefix = sizeof(u32);
    static constexpr usize body = prefix + 1 + sizeof(u32);
    reply(u8 type, u32 id) : data(body, 0) {
        data[prefix] = char(type);
        store_uint(data.data() + prefix + 1, id);
    }
    char type() const { return data[prefix]; }
    void set_count(u32 count) { store_uint(data.data() + body, count); }
    void number(u32 n) {
        n = byte_order<std::endian::big>(n);
        data.append(reinterpret_cast<const char *>(&n), sizeof n);
    }
    void wide(u64 n) {
        number(u32(n >> 32));
        number(u32(n));
    }
    void string(str_view s) {
        number(u32(s.size()));
        data.append(s);
    }
    void attributes(u64 size, u32 mode, u32 atime, u32 mtime) {
        number(rpc::snapshot_fields);
        wide(size);
        number(mode);
        number(atime);
        number(mtime);
    }
    u64 attributes(const fio::fd &f) {
        auto st = f.stat();
        attributes(st.size, st.mode, st.atime, st.mtime);
        return st.size;
    }
    usize send(export_link &link, counters *count = nullptr, u32 size = 0, bool snappy = false) {
        // Worker-local storage stays valid until the synchronous write returns.
        str *packet = &data;
        if (snappy && type() == u8(rpc::result::data)) {
            thread_local str encoded;
            constexpr auto payload = body + sizeof(u32);
            const auto length = load_uint<u32>(data.data() + body);
            const auto bytes = str_view(data).substr(payload, length);
            if (compress_payload(bytes, encoded, payload)) {
                std::memcpy(encoded.data(), data.data(), body);
                store_uint(encoded.data() + body, snappy_flag | u32(encoded.size() - payload));
                encoded.append(data, payload + length); // Optional EOF marker.
                packet = &encoded;
            }
        }
        store_uint(packet->data(), u32(packet->size() - prefix));
        link.write(*packet);
        if (count) {
            count->requests.fetch_add(1, std::memory_order_relaxed);
            count->received.fetch_add(size + 4, std::memory_order_relaxed);
            count->sent.fetch_add(packet->size(), std::memory_order_relaxed);
            if (error) count->errors.fetch_add(1, std::memory_order_relaxed);
        }
        return packet->size();
    }
};

inline reply status(u32 id, u32 code = rpc::code::ok) {
    reply out(u8(rpc::result::status), id);
    out.error = code != rpc::code::ok && code != rpc::code::eof;
    out.number(code);
    return out;
}
} // namespace ssho::export_server
