#pragma once
#include "types.hpp"
#include <chrono>

namespace ssho {
inline constexpr usize max_root = 4096;
namespace update {
inline constexpr u32 omit_access = 1, omit_write = 2, protect = 4, unprotect = 8;
inline constexpr u32 shrink_only = 16;
inline constexpr u32 mask = omit_access | omit_write | protect | unprotect | shrink_only;
} // namespace update
inline constexpr auto read_lease = std::chrono::milliseconds(10);
inline constexpr u32 transfer_block = 256 * 1024;
inline constexpr u32 read_limit = transfer_block;
inline constexpr usize watch_limit = 128;

// The launcher preserves the canonical Windows spelling. The mounted
// namespace exposes each drive under a lower-case component.
inline str mount_prefix(str name, bool windows) {
    if (windows && name.size() >= 3 && name[2] == ':') {
        name[1] = char(name[1] | 32);
        name.erase(2, 1);
    }
    return name;
}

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
