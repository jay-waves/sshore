#pragma once

#include "file_types.hpp"
#include "sfs.hpp"
#include <algorithm>
#include <filesystem>

namespace ssho::export_server {
namespace code = sfs::code;
struct failure { u32 code; };

inline void require(bool condition, u32 error = code::malformed) {
    if (!condition) throw failure{error};
}

inline std::filesystem::path relative_path(str_view name) {
    if (name.starts_with('/'))
        name.remove_prefix(1);
    if (name.empty())
        name = ".";
    require(name.find_first_of("\\:") == name.npos && !name.contains('\0'), code::denied);
    std::filesystem::path path(std::u8string_view(
        reinterpret_cast<const char8_t *>(name.data()), name.size()));
    require(!path.has_root_path() && std::ranges::find(path, "..") == path.end(), code::denied);

    path = path.lexically_normal();
    if (path.filename().empty())
        path = path.parent_path();
    return path;
}

inline str mount_relative_name(const std::filesystem::path &relative) {
    if (relative == ".") return "/";
    auto bytes = relative.generic_u8string();
    return str("/").append(reinterpret_cast<const char *>(bytes.data()), bytes.size());
}

inline fio::creation creation_mode(u32 flags) {
    constexpr u32 access = sfs::read | sfs::write;
    constexpr u32 create = sfs::create | sfs::exclusive | sfs::truncate;
    require(!(flags & sfs::append) || (flags & sfs::write), code::denied);
    require((flags & access) && !(flags & ~(access | create | sfs::append)), code::unsupported);
    require(!(flags & sfs::exclusive) || (flags & sfs::create), code::unsupported);
    if (!(flags & create)) return fio::creation::open_existing;
    require(flags & sfs::write, code::denied);
    if (flags & sfs::exclusive) return fio::creation::only_if_not_exist;
    return flags & sfs::create ? fio::creation::if_needed : fio::creation::open_existing;
}
} // namespace ssho::export_server
