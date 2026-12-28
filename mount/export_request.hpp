#pragma once

#include "export_fs.hpp"
#include "fs_rpc.hpp"
#include <algorithm>

namespace ssho::export_server {
struct failure { u32 code; };

inline fs::path relative_path(str_view name) {
    if (name.starts_with('/'))
        name.remove_prefix(1);
    if (name.empty())
        name = ".";
    if (name.find_first_of("\\:") != name.npos || name.contains('\0'))
        throw failure{rpc::code::denied};
    fs::path path(std::u8string_view(
        reinterpret_cast<const char8_t *>(name.data()), name.size()));
    if (path.has_root_path() || std::ranges::find(path, "..") != path.end())
        throw failure{rpc::code::denied};

    path = path.lexically_normal();
    if (path.filename().empty())
        path = path.parent_path();
    return path;
}

inline export_fs::creation creation_mode(u32 flags) {
    constexpr u32 access = rpc::read | rpc::write;
    constexpr u32 create = rpc::create | rpc::exclusive | rpc::truncate;
    if (!(flags & rpc::write) && (flags & rpc::append))
        throw failure{rpc::code::denied};
    if (!(flags & access) || (flags & ~(access | create | rpc::append)))
        throw failure{rpc::code::unsupported};
    if ((flags & rpc::exclusive) && !(flags & rpc::create))
        throw failure{rpc::code::unsupported};
    if (!(flags & create))
        return export_fs::creation::open_existing;
    if (!(flags & rpc::write))
        throw failure{rpc::code::denied};
    if (flags & rpc::exclusive)
        return export_fs::creation::only_if_not_exist;
    return flags & rpc::create ? export_fs::creation::if_needed : export_fs::creation::open_existing;
}
} // namespace ssho::export_server
