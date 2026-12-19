#pragma once
#include "types.hpp"

namespace ssho {
inline constexpr str_view limits_extension = "limits@openssh.com";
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
