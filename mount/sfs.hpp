#pragma once

#include "mount_protocol.hpp"
#include "file_types.hpp"

namespace ssho::sfs {
inline constexpr u32 protocol = 6;
inline constexpr u32 first_tag = 1;
using fid = u64;
inline constexpr fid root_fid = 0;
inline constexpr u32 max_frame = 1024 * 1024;
inline constexpr unsigned window = 64;
inline constexpr u32 attr_size = 1, attr_mode = 4, attr_times = 8;
inline constexpr u32 snapshot_fields = attr_size | attr_mode | attr_times;

namespace code {
inline constexpr u32 ok = 0, eof = 1, missing = 2, denied = 3, failure = 4,
                     malformed = 5, unsupported = 8, exists = 11;
}

enum class view : u8 { follow, link, canonical, target };
enum class result : u8 {
    status = 101, data = 103, name, attrs, extended = 201, chunk = 241, end, negotiated, attached, subscribed, walked, locked
};
inline constexpr u32 read = 1, write = 2, append = 4, create = 8, truncate = 16,
                     exclusive = 32, prefetch = 128;
inline constexpr u32 inline_limit = 16 * 1024;

using metadata = file_metadata;
struct block { str_view bytes; bool compressed; };
struct negotiated { u32 revision, msize; u8 features; };
struct attached { qid id; u8 writable, features; str_view host, platform, home, root; };

// Every path operand names a starting fid. Empty names address the fid itself.
// The schema owns both wire layouts and dispatch. Session methods own scheduling.
#define SSHO_SFS_SCHEMA(RPC, SESSION) \
    SESSION(version, 100, negotiated, negotiated, false, u32 revision, msize; u8 features;) \
    SESSION(attach, 104, attached, attached, false, fid root; u8 writable; str_view name;) \
    SESSION(flush, 108, status, status, false, u32 oldtag;) \
    RPC(walk, 110, walked, walked, false, fid base, newfid; str_view path;) \
    SESSION(openat, 12, attrs, attrs, flags & sfs::write, fid base, newfid; u32 flags, mode; \
        str_view path; fid release{};) \
    SESSION(read, 116, data, data, false, fid handle; u64 offset; u32 length;) \
    RPC(write, 118, status, status, true, fid handle; u64 offset; block data;) \
    RPC(clunk, 120, status, status, false, fid handle;) \
    RPC(statfs, 8, extended, extended, false, fid handle;) \
    RPC(getattr, 24, attrs, name, false, fid base; str_view path; u8 mode{};) \
    RPC(setattr, 26, attrs, attrs, true, fid base{}; str_view path{}; u32 options{}, flags{}; \
        u64 size{}; u32 mode{}, atime{}, mtime{};) \
    RPC(readdir, 40, chunk, end, false, fid base; str_view path;) \
    RPC(fsync, 50, status, status, true, fid handle;) \
    RPC(lock, 52, locked, locked, false, fid handle; u8 type; u64 start, length;) \
    RPC(mkdir, 72, attrs, attrs, true, fid base; str_view path; u32 mode{0700};) \
    RPC(renameat, 74, status, status, true, fid source; str_view from; fid dest; str_view to; u8 replace;) \
    RPC(unlinkat, 76, status, status, true, fid base; str_view path; u8 directory;) \
    SESSION(watch, 200, subscribed, subscribed, false, fid base; str_view path;) \
    SESSION(mounted, 202, extended, extended, false, str_view point;) \
    RPC(match, 204, extended, extended, false, fid base; str_view path, digest;)

enum class op : u8 {
#define SFS_ID(name, id, ...) name = id,
    SSHO_SFS_SCHEMA(SFS_ID, SFS_ID)
#undef SFS_ID
};

namespace msg {
#define SFS_MESSAGE(name, id, first, last, writes, ...) \
    struct name { \
        static constexpr auto opcode = op::name; \
        __VA_ARGS__ \
        constexpr bool needs_write() const { return bool(writes); } \
    };
SSHO_SFS_SCHEMA(SFS_MESSAGE, SFS_MESSAGE)
#undef SFS_MESSAGE

} // namespace msg

constexpr bool accepts(op request, result reply) {
    if (reply == result::status) return request != op::version;
    auto allowed = [reply](result a, result b) { return reply == a || reply == b; };
    switch (request) {
#define SFS_ACCEPT(name, id, first, last, ...) \
    case op::name: return allowed(result::first, result::last);
    SSHO_SFS_SCHEMA(SFS_ACCEPT, SFS_ACCEPT)
#undef SFS_ACCEPT
    }
    return false;
}

template<class Service>
constexpr void bind_methods(auto bind) {
#define SFS_BIND(name, ...) bind.template operator()<msg::name, &Service::name>();
#define SFS_SESSION(...)
    SSHO_SFS_SCHEMA(SFS_BIND, SFS_SESSION)
#undef SFS_SESSION
#undef SFS_BIND
}
#undef SSHO_SFS_SCHEMA
} // namespace ssho::sfs
