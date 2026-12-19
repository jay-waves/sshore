#pragma once
#include "types.hpp"

namespace ssho {
// Direct SSH exec only. The fixed command never contains a user path.
// A versioned preface immediately precedes libssh INIT on the same channel.
inline constexpr u32 mount_magic = 0x534d0001; // SM, revision 1
inline constexpr str_view mount_identity = "mount-v1@jay-waves.github.io";
inline constexpr usize max_root = 4096;
inline constexpr str_view match_digest = "match-sha256@jay-waves.github.io";
inline constexpr str_view realpath_stat = "realpath-stat@jay-waves.github.io";
inline constexpr str_view statvfs_ext = "statvfs@openssh.com";
inline constexpr str_view posix_rename = "posix-rename@openssh.com";
inline constexpr str_view open_at = "open-at@jay-waves.github.io";
inline constexpr str_view open_stat = "open-stat@jay-waves.github.io";
inline constexpr str_view fsync_ext = "fsync@openssh.com";
inline constexpr str_view limits_extension = "limits@openssh.com";
// EXTENDED update-stat v1: options, path or handle, then standard v3 ATTRS.
// A missing timestamp uses its native "leave unchanged" representation.
inline constexpr str_view update_stat = "update-stat@jay-waves.github.io";
namespace update {
inline constexpr u32 handle = 1, omit_access = 2, omit_write = 4, protect = 8, unprotect = 16;
inline constexpr u32 shrink_only = 32;
inline constexpr u32 mask = handle | omit_access | omit_write | protect | unprotect | shrink_only;
} // namespace update
inline constexpr u32 transfer_block = 256 * 1024;
inline constexpr str_view end_markers = "end-markers@jay-waves.github.io";
inline constexpr str_view directory_watch = "directory-watch@jay-waves.github.io";
inline constexpr u8 directory_change = 210;
inline constexpr usize watch_limit = 128;

inline bool valid_watch_path(str_view name) {
    if (name == "/")
        return true;
    if (!name.starts_with('/') || name.size() > 4096 || name.contains('\0'))
        return false;
    while (!name.empty()) {
        name.remove_prefix(1);
        const auto part = name.substr(0, name.find('/'));
        if (part.empty() || part == "." || part == "..")
            return false;
        name.remove_prefix(part.size());
    }
    return true;
}
} // namespace ssho
