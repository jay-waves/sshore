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

using metadata = file_metadata;

inline qid object_id(u32 mode, u64 volume, u64 ino, u64 stamp) noexcept {
    const u8 type = (mode & 0170000) == 0040000 ? 0x80 : (mode & 0170000) == 0120000 ? 2 : 0;
    return {type, u32(stamp ^ (stamp >> 32)), ino ^ (volume * 0x9e3779b97f4a7c15ULL)};
}

class fd {
protected:
    owner resource;

public:
    fd() = default;
    explicit fd(owner h) : resource(std::move(h)) {}
    auto get() const noexcept { return resource.get(); }
    metadata stat() const;
};

// A path handle pins an object without granting data IO. Directories can
// anchor subsequent native opens even after the original name is replaced.
struct path_handle : fd {
    using fd::fd;
    path_handle clone() const;
    path_handle walk(const fs::path &) const;
};

struct dir final : path_handle {
    using path_handle::path_handle;
    static dir open(const std::filesystem::path &path);
    std::filesystem::path current_path() const;
};

using file_key = arr<u64, 3>;

class file final : public fd {
    access_mask rights_;
    expected<usize> read_at(u64, std::span<char>) const noexcept;
    void write_at(u64, str_view) const;
    void apply(const attribute_update &) const;
    void set_size(u64) const;
    void flush() const;

    static void permit(bool allowed) {
        if (!allowed) throw std::system_error(std::make_error_code(std::errc::permission_denied));
    }

public:
    file(owner h, access_mask rights) : fd(std::move(h)), rights_(rights) {}
    access_mask access() const noexcept { return rights_; }
    bool can(access_mask bits) const noexcept { return (rights_ & bits) == bits; }
    bool writable() const noexcept { return rights_ & (access::write | access::resize); }

    expected<usize> read(u64 offset, std::span<char> buffer) const noexcept {
        if (!can(access::read)) return unexpected_error(std::errc::permission_denied);
        return read_at(offset, buffer);
    }
    void write(u64 offset, str_view data) const {
        permit(can(access::write));
        write_at(offset, data);
    }
    void setattr(const attribute_update &change) const {
        if (change.size) permit(writable());
        apply(change);
    }
    bool try_lock(lock_type, u64 start, u64 length) const;
    file_key identity() const noexcept;
    u64 size() const;
    void resize(u64 length) const {
        permit(writable());
        set_size(length);
    }
    void sync() const {
        permit(can(access::write));
        flush();
    }
    void close();
};

file reopen(const path_handle &, access_mask);
owner open_child(const path_handle &, const std::filesystem::path &, access_mask, creation, bool writable_on_create = true);

inline path_handle path_handle::walk(const fs::path &name) const {
    return path_handle(open_child(*this, name, access::inspect, creation::open_existing));
}

inline dir open_dir(const path_handle &root, const std::filesystem::path &name, creation create = creation::open_existing) {
    return dir(open_child(root, name, access::enumerate, create));
}

inline file open_file(const path_handle &root, const std::filesystem::path &name, access_mask mode,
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
