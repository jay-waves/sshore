#pragma once

#include "byte_order.hpp"
#include "export_platform.hpp"
#include "mount_link.hpp"
#include "mount_protocol.hpp"
#include "snappy_frame.hpp"
#include <libssh/sftp.h>
#include <bit>
#include <chrono>
#include <cstring>
#include <mutex>

namespace ssho::export_server {
namespace io = LLFIO_V2_NAMESPACE;

struct failure { u32 code; };

struct input {
    str_view data;
    str_view take(size_t n) {
        if (n > data.size())
            throw failure{SSH_FX_BAD_MESSAGE};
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
            throw failure{SSH_FX_BAD_MESSAGE};
    }
};

struct attribute_change {
    u32 flags, options, mode{}, atime{}, mtime{};
    u64 size{};

    explicit attribute_change(input in, u32 opts = 0) : flags(in.number()), options(opts) {
        const auto omit = options & (update::omit_access | update::omit_write);
        const auto protection = options & (update::protect | update::unprotect);
        if ((options & ~update::mask) || omit == (update::omit_access | update::omit_write) ||
            (omit && !(flags & SSH_FILEXFER_ATTR_ACMODTIME)) ||
            ((options & update::shrink_only) &&
             (flags != SSH_FILEXFER_ATTR_SIZE || protection)) ||
            protection == (update::protect | update::unprotect) ||
            (protection && (flags & SSH_FILEXFER_ATTR_PERMISSIONS)))
            throw failure{SSH_FX_BAD_MESSAGE};
        // Decode the entire packet before the first mutation.
        if (flags & ~(SSH_FILEXFER_ATTR_SIZE | SSH_FILEXFER_ATTR_PERMISSIONS | SSH_FILEXFER_ATTR_ACMODTIME))
            throw failure{SSH_FX_OP_UNSUPPORTED};
        if (flags & SSH_FILEXFER_ATTR_SIZE) {
            size = in.number<u64>();
            if (size > INT64_MAX)
                throw failure{SSH_FX_FAILURE};
        }
        if (flags & SSH_FILEXFER_ATTR_PERMISSIONS)
            mode = in.number() & 07777;
        if (flags & SSH_FILEXFER_ATTR_ACMODTIME) {
            atime = in.number();
            mtime = in.number();
        }
        in.finish();
    }

};

struct counters {
    u64 requests{}, received{}, sent{}, errors{};
};

struct reply {
    bool error{};
    str data;
    // Reserve the frame prefix so a reply takes one stream write under the lock.
    static constexpr usize prefix = sizeof(u32);
    static constexpr usize body = prefix + 1 + sizeof(u32);
    reply(u8 type, u32 id) : data(body, 0) {
        data[prefix] = char(type);
        set_id(id);
    }
    char type() const { return data[prefix]; }
    void set_id(u32 id) { store_uint(data.data() + prefix + 1, id); }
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
        number(SSH_FILEXFER_ATTR_SIZE | SSH_FILEXFER_ATTR_PERMISSIONS | SSH_FILEXFER_ATTR_ACMODTIME);
        wide(size);
        number(mode);
        number(atime);
        number(mtime);
    }
    u64 attributes(const io::handle &f) {
        using want = io::stat_t::want;
        io::stat_t st(f, want::type | want::size | want::perms | want::atim | want::mtim);
        bool dir = st.st_type == fs::file_type::directory;
        const bool link = st.st_type == fs::file_type::symlink;
        if (!dir && !link && st.st_type != fs::file_type::regular)
            throw failure{SSH_FX_OP_UNSUPPORTED};
        const u32 mode = export_server::file_mode(f, st);
        using namespace std::chrono;
        attributes(st.st_size, mode, u32(duration_cast<seconds>(st.st_atim.time_since_epoch()).count()),
                   u32(duration_cast<seconds>(st.st_mtim.time_since_epoch()).count()));
        return st.st_size;
    }
    void send(export_link &link, counters *count = nullptr, u32 size = 0, bool snappy = false) {
        // Worker-local storage stays valid until the synchronous write returns.
        str *packet = &data;
        if (snappy && type() == SSH_FXP_DATA) {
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
        static std::mutex metrics;
        if (count) {
            std::lock_guard lock(metrics);
            ++count->requests;
            count->received += size + 4;
            count->sent += packet->size();
            count->errors += error;
        }
    }
};

inline reply status(u32 id, u32 code = SSH_FX_OK) {
    reply out(SSH_FXP_STATUS, id);
    out.error = code != SSH_FX_OK && code != SSH_FX_EOF;
    out.number(code);
    out.string({});
    out.string({});
    return out;
}
} // namespace ssho::export_server
