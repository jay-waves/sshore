#pragma once

#include "file_types.hpp"
#include <filesystem>
#include <utility>
#ifndef _WIN32
#include "unique_fd.hpp"
#endif

namespace ssho { namespace fs = std::filesystem; }

namespace ssho::fio {
#ifdef _WIN32
struct close_handle { void operator()(void *) const noexcept; };
using owner = std::unique_ptr<void, close_handle>;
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
    auto get() const noexcept { return resource.get(); }
    metadata stat() const;
};

struct dir final : fd {
    using fd::fd;
    static dir open(const std::filesystem::path &path);
    std::filesystem::path current_path() const;
};

using file_key = arr<u64, 3>;

class file final : public fd {
    access mode_;

public:
    file(owner h, access mode) : fd(std::move(h)), mode_(mode) {}
    access mode() const noexcept { return mode_; }
    bool writable() const noexcept { return fio::writable(mode_); }
    expected<usize> read(u64 offset, std::span<char> buffer) const noexcept;
    void write(u64 offset, str_view data) const;
    void setattr(const attribute_update &change) const;
    file_key identity() const noexcept;
    u64 size() const;
    void resize(u64 length) const;
    void sync() const;
    void close();
};

owner open_child(const dir &, const std::filesystem::path &, access, creation, bool writable_on_create = true);

inline dir open_dir(const dir &root, const std::filesystem::path &name, creation create = creation::open_existing) {
    return dir(open_child(root, name, access::enumerate, create));
}

inline file open_file(const dir &root, const std::filesystem::path &name, access mode,
                      creation create = creation::open_existing, bool writable_on_create = true) {
    return file(open_child(root, name, mode, create, writable_on_create), mode);
}

// One exporter can grant short read leases for a local file. A competing
// writer signals the holder without locking any byte of the user's file.
class read_claim {
    owner marker;
public:
    const file_key key;
    read_claim(file_key, bool writing);
    bool available() const noexcept;
    bool owned() const noexcept { return bool(marker); }
};
} // namespace ssho::fio
