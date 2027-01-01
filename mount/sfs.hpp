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

enum class op : u8 {
    lookup = 1, list, open, close, read, write, setattr, remove, rename, sync,
    mounted, space, match, watch, scope,
    hello = 240
};
enum class lookup : u8 { path, link, handle, canonical, target };
enum class result : u8 {
    status = 101, data = 103, name, attrs, extended = 201, snapshot = extended, page = 241, last, ready
};
constexpr bool accepts(op request, result reply) {
    if (reply == result::status) return request != op::hello;
    switch (request) {
    case op::hello: return reply == result::ready;
    case op::list: return reply == result::page || reply == result::last;
    case op::lookup: return reply == result::attrs || reply == result::name;
    case op::scope:
    case op::mounted:
    case op::space:
    case op::match:
    case op::open:
    case op::setattr: return reply == result::snapshot;
    case op::read: return reply == result::data;
    default: return false;
    }
}
inline constexpr u32 read = 1, write = 2, append = 4, create = 8, truncate = 16,
                     exclusive = 32, directory = 64, prefetch = 128;
inline constexpr u32 inline_limit = 16 * 1024;

// shoreFS v3. Declaration order is wire order. Views borrow the current packet.
struct metadata { u64 size; u32 mode, atime, mtime; };
struct block { str_view bytes; bool compressed; };
struct ready { str_view identity; u32 capabilities; };

namespace msg {
struct hello { static constexpr auto opcode = op::hello; str_view root; u8 features; };
struct lookup { static constexpr auto opcode = op::lookup; u8 mode; str_view path; };
struct fstat { static constexpr auto opcode = op::lookup; u8 mode; u64 handle; };
struct list { static constexpr auto opcode = op::list; str_view path; };
struct open {
    static constexpr auto opcode = op::open;
    u32 flags, mode;
    str_view path;
    u64 release{};
};
struct mkdir { static constexpr auto opcode = op::open; u32 flags; str_view path; };
struct close { static constexpr auto opcode = op::close; u64 handle; };
struct read { static constexpr auto opcode = op::read; u64 handle, offset; u32 length; };
struct write { static constexpr auto opcode = op::write; u64 handle, offset; block data; };
struct setattr {
    static constexpr auto opcode = op::setattr;
    u32 options{};
    u64 handle{};
    str_view path{};
    u32 flags{};
    u64 size{};
    u32 mode{}, atime{}, mtime{};
};
struct remove { static constexpr auto opcode = op::remove; u8 directory; str_view path; };
struct rename { static constexpr auto opcode = op::rename; u8 replace; str_view from, to; };
struct sync { static constexpr auto opcode = op::sync; u64 handle; };
struct mounted { static constexpr auto opcode = op::mounted; str_view point; };
struct space { static constexpr auto opcode = op::space; str_view path; };
struct match { static constexpr auto opcode = op::match; str_view path, digest; };
struct watch { static constexpr auto opcode = op::watch; str_view path, remove; };
struct scope { static constexpr auto opcode = op::scope; str_view key, path; };
} // namespace msg
} // namespace ssho::sfs
