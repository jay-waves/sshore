#pragma once

#include "export_fs.hpp"

namespace ssho::export_server {

struct directory_entry {
    str name;
    u64 size;
    u32 mode, atime, mtime;
};

class directory_cursor {
    struct state;
    std::unique_ptr<state> impl;
public:
    directory_cursor(const export_fs::directory &directory, bool filter_root);
    ~directory_cursor();
    directory_cursor(directory_cursor &&) noexcept;
    directory_cursor &operator=(directory_cursor &&) noexcept;
    vec<directory_entry> next(usize max_bytes, bool &eof);
};

u32 file_mode(const export_fs::io::handle &file, bool directory, bool link, u32 permissions);
void apply_attributes(export_fs::file &file, bool writable_handle,
                      u32 flags, u32 options, u32 mode, u32 atime, u32 mtime, u64 size);
bool management_name(const export_fs::path &name);
bool management_alias(const export_fs::path &name);
str wire_path(const export_fs::path &path);
export_fs::path requested_root(str_view name, const export_fs::path &home);

struct selected_root {
    export_fs::io::path_handle handle;
    const char *platform;
    str name;
};
selected_root select_root(const export_fs::path &path);
arr<u64, 11> volume_info(const export_fs::io::handle &file, bool read_only);
opt<str> read_link(const export_fs::io::path_handle &root, const export_fs::path &path);
bool supports_readlink();
}
