#pragma once

#include "file_types.hpp"
#include "sfs.hpp"
#include <algorithm>

namespace ssho::export_server {
struct failure { u32 code; };

inline fs::path relative_path(str_view name) {
    if (name.starts_with('/'))
        name.remove_prefix(1);
    if (name.empty())
        name = ".";
    if (name.find_first_of("\\:") != name.npos || name.contains('\0'))
        throw failure{sfs::code::denied};
    fs::path path(std::u8string_view(
        reinterpret_cast<const char8_t *>(name.data()), name.size()));
    if (path.has_root_path() || std::ranges::find(path, "..") != path.end())
        throw failure{sfs::code::denied};

    path = path.lexically_normal();
    if (path.filename().empty())
        path = path.parent_path();
    return path;
}

inline fio::creation creation_mode(u32 flags) {
    constexpr u32 access = sfs::read | sfs::write;
    constexpr u32 create = sfs::create | sfs::exclusive | sfs::truncate;
    if (!(flags & sfs::write) && (flags & sfs::append))
        throw failure{sfs::code::denied};
    if (!(flags & access) || (flags & ~(access | create | sfs::append)))
        throw failure{sfs::code::unsupported};
    if ((flags & sfs::exclusive) && !(flags & sfs::create))
        throw failure{sfs::code::unsupported};
    if (!(flags & create))
        return fio::creation::open_existing;
    if (!(flags & sfs::write))
        throw failure{sfs::code::denied};
    if (flags & sfs::exclusive)
        return fio::creation::only_if_not_exist;
    return flags & sfs::create ? fio::creation::if_needed : fio::creation::open_existing;
}
} // namespace ssho::export_server
