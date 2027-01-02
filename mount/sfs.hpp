#pragma once

#include "mount_protocol.hpp"
#include "file_types.hpp"

namespace ssho::sfs {
inline constexpr u32 protocol = 9;
inline constexpr u32 first_tag = 1;
using fid = u64;
inline constexpr fid root_fid = 0;
inline constexpr u32 max_frame = 1024 * 1024;
inline constexpr unsigned window = 64;
inline constexpr u32 attr_size = 1, attr_mode = 4, attr_times = 8;
inline constexpr u32 snapshot_fields = attr_size | attr_mode | attr_times;

namespace code {
inline constexpr u32 ok = 0, missing = 2, denied = 3, failure = 4,
                     malformed = 5, unsupported = 8, exists = 11, is_directory = 24;
}

enum class view : u8 { follow, link };
enum class result : u8 {
    status = 101, data = 103, name, attrs, extended = 201, chunk = 241, end, negotiated, attached, subscribed, walked, locked
};
inline constexpr u32 read = 1, write = 2, append = 4, create = 8, truncate = 16,
                     exclusive = 32;

using metadata = file_metadata;
struct block { str_view bytes; bool compressed; };
struct negotiated { u32 revision, msize; u8 features; };
struct attached { qid id; u8 writable, features; str_view host, platform, home, root; };

enum class op : u8 {
    statfs = 8, openat = 12, readlink = 22, getattr = 24, setattr = 26, readdir = 40, fsync = 50, lock = 52,
    mkdir = 72, renameat = 74, unlinkat = 76, version = 100, attach = 104, flush = 108,
    walk = 110, read = 116, write = 118, clunk = 120, watch = 200, mounted = 202, match = 204, resolve = 206
};

// Only non-static fields participate in aggregate initialization and PFR traversal.
namespace msg {
struct version {
    static constexpr auto opcode = op::version;
    u32 revision, msize;
    u8 features;
};
struct attach {
    static constexpr auto opcode = op::attach;
    fid root;
    u8 writable;
    str_view name;
};
struct flush {
    static constexpr auto opcode = op::flush;
    u32 oldtag;
};
struct walk {
    static constexpr auto opcode = op::walk;
    fid base, newfid;
    str_view path;
};
struct openat {
    static constexpr auto opcode = op::openat;
    fid base, newfid;
    u32 flags, mode;
    str_view path;
    read_range first{};
    constexpr bool needs_write() const { return flags & sfs::write; }
};
struct read {
    static constexpr auto opcode = op::read;
    fid handle;
    read_range range;
};
struct write {
    static constexpr auto opcode = op::write;
    static constexpr bool mutating = true;
    fid handle;
    u64 offset;
    block data;
    u8 attributes{};
};
struct clunk {
    static constexpr auto opcode = op::clunk;
    fid handle;
};
struct statfs {
    static constexpr auto opcode = op::statfs;
    fid handle;
};
template<op Code> struct path_query {
    static constexpr auto opcode = Code;
    fid base;
    str_view path;
};
using readlink = path_query<op::readlink>;
using resolve = path_query<op::resolve>;

struct getattr {
    static constexpr auto opcode = op::getattr;
    fid base;
    str_view path;
    u8 mode{};
};
struct setattr {
    static constexpr auto opcode = op::setattr;
    static constexpr bool mutating = true;
    fid base{};
    str_view path{};
    u32 options{}, flags{};
    u64 size{};
    u32 mode{}, atime{}, mtime{};
};
using readdir = path_query<op::readdir>;
struct fsync {
    static constexpr auto opcode = op::fsync;
    static constexpr bool mutating = true;
    fid handle;
};
struct lock {
    static constexpr auto opcode = op::lock;
    fid handle;
    u8 type;
    u64 start, length;
};
struct mkdir {
    static constexpr auto opcode = op::mkdir;
    static constexpr bool mutating = true;
    fid base;
    str_view path;
    u32 mode{0700};
};
struct renameat {
    static constexpr auto opcode = op::renameat;
    static constexpr bool mutating = true;
    fid source;
    str_view from;
    fid dest;
    str_view to;
    u8 replace;
};
struct unlinkat {
    static constexpr auto opcode = op::unlinkat;
    static constexpr bool mutating = true;
    fid base;
    str_view path;
    u8 directory;
};
using watch = path_query<op::watch>;
struct mounted {
    static constexpr auto opcode = op::mounted;
    str_view point;
};
struct match {
    static constexpr auto opcode = op::match;
    fid base;
    str_view path, digest;
};
} // namespace msg

constexpr bool accepts(op request, result reply) {
    if (reply == result::status) return request != op::version;
    switch (request) {
    case op::version: return reply == result::negotiated;
    case op::attach: return reply == result::attached;
    case op::walk: return reply == result::walked;
    case op::read: return reply == result::data;
    case op::readlink:
    case op::resolve: return reply == result::name;
    case op::write:
    case op::getattr:
    case op::openat:
    case op::setattr:
    case op::mkdir: return reply == result::attrs;
    case op::readdir: return reply == result::chunk || reply == result::end;
    case op::lock: return reply == result::locked;
    case op::watch: return reply == result::subscribed;
    case op::statfs:
    case op::mounted:
    case op::match: return reply == result::extended;
    default: return false;
    }
}
} // namespace ssho::sfs
