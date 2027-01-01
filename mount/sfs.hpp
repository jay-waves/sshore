#pragma once

#include "mount_protocol.hpp"

namespace ssho::sfs {
inline constexpr u32 version = 5;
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

enum class lookup : u8 { path, link, canonical, target };
enum class result : u8 {
    status = 101, data = 103, name, attrs, extended = 201, snapshot = extended, chunk = 241, end, ready, subscribed
};
inline constexpr u32 read = 1, write = 2, append = 4, create = 8, truncate = 16,
                     exclusive = 32, prefetch = 128;
inline constexpr u32 inline_limit = 16 * 1024;

// shoreFS v5. Declaration order is wire order. Views borrow the current packet.
struct metadata { u64 size; u32 mode, atime, mtime; };
struct block { str_view bytes; bool compressed; };
struct ready { str_view identity; u32 capabilities; };

// One v5 schema drives request encoding, reply validation and server binding.
// RPC methods are named after their request. Session operations own their I/O.
// Columns: name, wire ID, success kind, alternate kind, write requirement, request fields.
#define SSHO_SFS_SCHEMA(RPC, SESSION)                                                                   \
    RPC(lookup,   1, attrs,    name,     false, u8 mode; str_view path;)                                \
    RPC(list,     2, chunk,    end,     false, str_view path;)                                         \
    RPC(openat,   3, snapshot, snapshot, flags & sfs::write, fid base, newfid; u32 flags, mode;        \
        str_view path; fid release{};)                                                                  \
    RPC(clunk,    4, status,   status,   false, fid handle;)                                            \
    RPC(walk,    16, attrs,    attrs,    false, fid base, newfid; str_view path;)                        \
    RPC(fstat,   17, attrs,    attrs,    false, fid handle;)                                            \
    RPC(mkdir,   18, status,   status,   true, str_view path;)                                         \
    SESSION(read, 5, data,     data,     false, fid handle; u64 offset; u32 length;)                        \
    RPC(write,    6, status,   status,   true, fid handle; u64 offset; block data;)                         \
    RPC(setattr,  7, snapshot, snapshot, true, u32 options{}; fid handle{}; str_view path{};            \
                                         u32 flags{}; u64 size{}; u32 mode{}, atime{}, mtime{};)        \
    RPC(remove,   8, status,   status,   true, u8 directory; str_view path;)                            \
    RPC(rename,   9, status,   status,   true, u8 replace; str_view from, to;)                          \
    RPC(sync,    10, status,   status,   true, fid handle;)                                             \
    SESSION(mounted, 11, extended, extended, false, str_view point;)                                    \
    RPC(space,   12, extended, extended, false, str_view path;)                                         \
    RPC(match,   13, extended, extended, false, str_view path, digest;)                                 \
    SESSION(watch, 14, subscribed, subscribed, false, str_view path;)                                 \
    RPC(scope,   15, extended, extended, false, str_view key, path;)                                    \
    SESSION(flush, 19, status, status, false, u32 oldtag;)                                             \
    SESSION(hello, 240, ready, ready,    false, str_view root; u8 features;)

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
    if (reply == result::status) return request != op::hello;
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
