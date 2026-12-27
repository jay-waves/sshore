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

class handle {
protected:
    owner resource;

public:
    handle() = default;
    explicit handle(owner h) : resource(std::move(h)) {}
#ifdef _WIN32
    HANDLE get() const noexcept { return resource.get(); }
#else
    int get() const noexcept { return resource.value; }
#endif
    metadata stat() const;
};

struct dir final : handle {
    using handle::handle;
    static dir open(const std::filesystem::path &path);
    std::filesystem::path current_path() const;
};

struct file final : handle {
    using handle::handle;
    result<usize> read(u64 offset, std::span<char> buffer) const noexcept;
    void write(u64 offset, str_view data, bool append) const;
    u64 size() const;
    void resize(u64 length) const;
    void sync() const;
    void close();
};
} // namespace ssho::fio
