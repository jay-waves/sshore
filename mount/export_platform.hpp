#pragma once

#include "export_fs.hpp"
#include <map>

namespace ssho::export_server {

struct directory_entry {
    str_view name;
    u64 size;
    u32 mode, atime, mtime;
};

class directory_cursor {
    struct state;
    std::unique_ptr<state> impl;
public:
    directory_cursor(const fio::dir &directory, bool filter_root);
    ~directory_cursor();
    directory_cursor(directory_cursor &&) noexcept;
    directory_cursor &operator=(directory_cursor &&) noexcept;
    // The name borrows the cursor buffer until the next call.
    opt<directory_entry> next();
};

void apply_attributes(fio::file &file, bool writable_handle,
                      u32 flags, u32 options, u32 mode, u32 atime, u32 mtime, u64 size);
bool management_name(const export_fs::path &name);
bool management_alias(const export_fs::path &name);
str wire_path(const export_fs::path &path);
using drive_roots = std::map<char, opt<fio::dir>>;

struct selected_root {
    fio::dir handle;
    const char *platform;
    str name;
    drive_roots drives{};
};
selected_root select_root(str_view request, const export_fs::path &home);
arr<u64, 11> volume_info(const fio::fd &file, bool read_only);
opt<str> read_link(const fio::dir &root, const export_fs::path &path);
bool supports_readlink();
}

namespace ssho::export_host {
str host_name();
export_fs::path login_home();
void configure_stdio();
int run(int argc, const char *const *argv);
} // namespace ssho::export_host
