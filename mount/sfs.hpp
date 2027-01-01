#pragma once

#include "mount_protocol.hpp"

namespace ssho::sfs {
inline constexpr u32 version = 3;
inline constexpr u32 max_frame = 1024 * 1024;
inline constexpr unsigned window = 64;
inline constexpr u32 attr_size = 1, attr_mode = 4, attr_times = 8;
inline constexpr u32 snapshot_fields = attr_size | attr_mode | attr_times;

namespace code {
inline constexpr u32 ok = 0, eof = 1, missing = 2, denied = 3, failure = 4,
                     malformed = 5, unsupported = 8, exists = 11;
}

enum class lookup : u8 { path, link, handle, canonical, target };
enum class result : u8 {
    status = 101, data = 103, name, attrs, extended = 201, snapshot = extended, page = 241, last, ready
};
inline constexpr u32 read = 1, write = 2, append = 4, create = 8, truncate = 16,
                     exclusive = 32, directory = 64, prefetch = 128;
inline constexpr u32 inline_limit = 16 * 1024;

// shoreFS v3. Declaration order is wire order. Views borrow the current packet.
struct metadata { u64 size; u32 mode, atime, mtime; };
struct block { str_view bytes; bool compressed; };
struct ready { str_view identity; u32 capabilities; };

// One v3 schema drives request encoding, reply validation and server binding.
// RPC methods are named after their request. Session operations own their I/O.
// Columns: name, wire ID, success kind, alternate kind, request fields.
#define SSHO_SFS_SCHEMA(RPC, SESSION)                                                        \
    RPC(lookup,   1, attrs,    name,     u8 mode; str_view path;)                            \
    RPC(list,     2, page,     last,     str_view path;)                                     \
    RPC(open,     3, snapshot, snapshot, u32 flags, mode; str_view path; u64 release{};)      \
    RPC(close,    4, status,   status,   u64 handle;)                                        \
    SESSION(read, 5, data,     data,     u64 handle, offset; u32 length;)                    \
    RPC(write,    6, status,   status,   u64 handle, offset; block data;)                     \
    RPC(setattr,  7, snapshot, snapshot, u32 options{}; u64 handle{}; str_view path{};       \
                                         u32 flags{}; u64 size{}; u32 mode{}, atime{}, mtime{};) \
    RPC(remove,   8, status,   status,   u8 directory; str_view path;)                        \
    RPC(rename,   9, status,   status,   u8 replace; str_view from, to;)                      \
    RPC(sync,    10, status,   status,   u64 handle;)                                        \
    SESSION(mounted, 11, extended, extended, str_view point;)                                 \
    RPC(space,   12, extended, extended, str_view path;)                                      \
    RPC(match,   13, extended, extended, str_view path, digest;)                              \
    RPC(watch,   14, status,   status,   str_view path, remove;)                             \
    RPC(scope,   15, extended, extended, str_view key, path;)                                 \
    SESSION(hello, 240, ready, ready,    str_view root; u8 features;)

enum class op : u8 {
#define SFS_ID(name, id, ...) name = id,
    SSHO_SFS_SCHEMA(SFS_ID, SFS_ID)
#undef SFS_ID
};

namespace msg {
#define SFS_MESSAGE(name, id, first, last, ...) \
    struct name { static constexpr auto opcode = op::name; __VA_ARGS__ };
SSHO_SFS_SCHEMA(SFS_MESSAGE, SFS_MESSAGE)
#undef SFS_MESSAGE

// Alternate layouts selected by the leading discriminator.
struct fstat { static constexpr auto opcode = op::lookup; u8 mode; u64 handle; };
struct mkdir { static constexpr auto opcode = op::open; u32 flags; str_view path; };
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
