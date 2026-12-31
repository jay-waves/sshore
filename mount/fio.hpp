#pragma once

#include "types.hpp"
#include <filesystem>
#include <utility>
#ifdef _WIN32
#include <windows.h>
#include <wil/resource.h>
#else
#include "unique_fd.hpp"
#endif

namespace ssho::fio {
#ifdef _WIN32
using owner = wil::unique_hfile;
#else
using owner = unique_fd;
#endif

struct metadata {
    u64 size;
    u32 mode, atime, mtime;
};

class fd {
protected:
    owner resource;

public:
    fd() = default;
    explicit fd(owner h) : resource(std::move(h)) {}
#ifdef _WIN32
    HANDLE get() const noexcept { return resource.get(); }
#else
    int get() const noexcept { return resource.value; }
#endif
    metadata stat() const;
};

struct dir final : fd {
    using fd::fd;
    static dir open(const std::filesystem::path &path);
    std::filesystem::path current_path() const;
};

using file_key = arr<u64, 3>;

struct file final : fd {
    using fd::fd;
    expected<usize> read(u64 offset, std::span<char> buffer) const noexcept;
    void write(u64 offset, str_view data, bool append) const;
    file_key identity() const noexcept;
    u64 size() const;
    void resize(u64 length) const;
    void sync() const;
    void close();
};

enum class creation { open_existing, only_if_not_exist, if_needed };

enum class access { inspect, inspect_link, enumerate, watch, read, write, attributes, resize, remove, remove_dir, rename };

owner open_child(const dir &, const std::filesystem::path &, access, creation, bool writable_on_create = true);

inline dir open_dir(const dir &root, const std::filesystem::path &name, creation create = creation::open_existing) {
    return dir(open_child(root, name, access::enumerate, create));
}

inline file open_file(const dir &root, const std::filesystem::path &name, access mode,
                      creation create = creation::open_existing, bool writable_on_create = true) {
    return file(open_child(root, name, mode, create, writable_on_create));
}

// One exporter can grant short read leases for a local file. A competing
// writer signals the holder without locking any byte of the user's file.
class read_claim {
#ifdef _WIN32
    wil::unique_handle marker;
#else
    unique_fd marker;
#endif
public:
    const file_key key;
    read_claim(file_key, bool writing);
    bool available() const noexcept;
    bool owned() const noexcept {
#ifdef _WIN32
        return bool(marker);
#else
        return marker.value >= 0;
#endif
    }
};
} // namespace ssho::fio
