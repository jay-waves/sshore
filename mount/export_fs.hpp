#pragma once

#include "fio.hpp"

namespace ssho::export_fs {
using path = fs::path;
inline auto parent(const fio::path_handle &root, const path &name) {
    return fio::open_dir(root, name.has_parent_path() ? name.parent_path() : ".");
}

fio::metadata mkdir(const fio::path_handle &, const path &, u32 mode);
void remove(const fio::path_handle &, const path &, bool is_dir);
void rename(const fio::path_handle &, const path &from, const fio::path_handle &target, const path &to, bool replace);
bool match_sha256(const fio::path_handle &, const path &, str_view expected);
} // namespace ssho::export_fs
