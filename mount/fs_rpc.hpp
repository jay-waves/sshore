#pragma once

#include "mount_protocol.hpp"

namespace ssho::rpc {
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
} // namespace ssho::rpc
