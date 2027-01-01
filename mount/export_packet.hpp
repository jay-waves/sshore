#pragma once

#include "sfs_codec.hpp"
#include "export_platform.hpp"
#include "mount_protocol.hpp"
#include "snappy_frame.hpp"
#include "export_request.hpp"
#include <bit>
#include <chrono>
#include <cstring>
#include <utility>

namespace ssho::export_server {

[[noreturn]] inline void malformed(const char *) { throw failure{sfs::code::malformed}; }
using input = sfs::reader<malformed>;

inline void validate(const sfs::msg::setattr &change) {
    const auto options = change.options, flags = change.flags;
    const auto omit = options & (update::omit_access | update::omit_write);
    const auto protection = options & (update::protect | update::unprotect);
    if ((options & ~update::mask) || omit == (update::omit_access | update::omit_write) ||
        (omit && !(flags & sfs::attr_times)) ||
        ((options & update::shrink_only) && (flags != sfs::attr_size || protection)) ||
        protection == (update::protect | update::unprotect) ||
        (protection && (flags & sfs::attr_mode)))
        throw failure{sfs::code::malformed};
    if (flags & ~sfs::snapshot_fields) throw failure{sfs::code::unsupported};
    if (change.size > INT64_MAX) throw failure{sfs::code::failure};
}

struct reply {
    str data;
    // Reserve the frame prefix so a reply takes one stream write under the lock.
    static constexpr usize body = sfs::header_size;
    reply(u8 type, u32 id, str storage = {}) : data(std::move(storage)) {
        sfs::start_frame(data, type, id);
    }
    u8 type() const { return u8(data[sfs::prefix_size]); }
    void set_count(u32 count) { store_uint(data.data() + body, count); }
    void add(const auto &value) { sfs::encode(data, value); }
    void attributes(u64 size, u32 mode, u32 atime, u32 mtime) {
        add(sfs::snapshot_fields);
        add(sfs::metadata{size, mode, atime, mtime});
    }
    u64 attributes(const fio::fd &f) {
        auto st = f.stat();
        attributes(st.size, st.mode, st.atime, st.mtime);
        return st.size;
    }
    void compress() {
        thread_local str encoded;
        constexpr auto payload = body + sizeof(u32);
        const auto length = load_uint<u32>(data.data() + body);
        const auto bytes = str_view(data).substr(payload, length);
        if (compress_payload(bytes, encoded, payload)) {
            std::memcpy(encoded.data(), data.data(), body);
            store_uint(encoded.data() + body, snappy_flag | u32(encoded.size() - payload));
            encoded.append(data, payload + length); // Revision and optional EOF marker.
            data.swap(encoded);
        }
    }

    str_view frame() {
        sfs::finish_frame(data);
        return data;
    }
};

inline reply status(u32 id, u32 code = sfs::code::ok) {
    reply out(u8(sfs::result::status), id);
    out.add(code);
    return out;
}
} // namespace ssho::export_server
