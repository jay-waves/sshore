#pragma once
#include "types.hpp"

namespace ssho {
// INIT selects an export with r/w + root, or asks for the preselected peer.
// VERSION carries access, stats and hostname, plus physical paths on direct mounts.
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

// Requests may be home-relative. The resolved paths in the reply are absolute.
inline bool valid_mount_root(str_view path) {
    return !path.empty() && path.size() <= max_root && !path.contains('\0') &&
           path.find_first_of("\r\n") == path.npos;
}

inline bool valid_resolved_root(str_view path) {
    return path.starts_with('/') && valid_mount_root(path);
}

inline bool valid_export_path(str_view name) {
    if (name == "/")
        return true;
    if (!name.starts_with('/') || name.size() > max_root || name.contains('\0'))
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
