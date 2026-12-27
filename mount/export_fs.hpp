#pragma once

#include "fio.hpp"

namespace ssho {
namespace fs = std::filesystem;
}

namespace ssho::export_fs {
using path = fs::path;
enum class creation { open_existing, only_if_not_exist, if_needed };

enum class access { inspect, inspect_link, enumerate, watch, read, write, attributes, resize, remove, remove_dir, rename };

fio::owner open_child(const fio::dir &, const path &, access, creation, bool writable_on_create = true);

inline fio::dir open_dir(const fio::dir &root, const path &name, creation create = creation::open_existing) {
    return fio::dir(open_child(root, name, access::enumerate, create));
}

inline fio::file open_file(const fio::dir &root, const path &name, access mode,
                           creation create = creation::open_existing, bool writable_on_create = true) {
    return fio::file(open_child(root, name, mode, create, writable_on_create));
}

inline auto parent(const fio::dir &root, const path &name) {
    return open_dir(root, name.has_parent_path() ? name.parent_path() : ".");
}

void mkdir(const fio::dir &, const path &);
void remove(const fio::dir &, const path &, bool is_dir);
void rename(const fio::dir &, const path &from, const path &to, bool replace);
bool match_sha256(const fio::dir &, const path &, str_view expected);
} // namespace ssho::export_fs
