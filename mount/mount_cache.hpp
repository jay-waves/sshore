#pragma once

#include "types.hpp"
#include <algorithm>
#include <span>
#include <ankerl/unordered_dense.h>
#include <chrono>
#include <list>
#include <memory>
#include <optional>
#include <string_view>
#include <utility>

namespace ssho {
inline str_view mount_parent(str_view name) {
    const auto slash = name.rfind('/');
    return slash == 0 || slash == name.npos ? str_view("/") : name.substr(0, slash);
}

// A watch names the dirty parent, not the child that moved.
inline bool mount_subtree(str_view dir, str_view path) {
    return dir.empty() || dir == "/" || path == dir ||
           (path.starts_with(dir) && path[dir.size()] == '/');
}

struct attrs {
    u64 filesize;
    u32 mtime;
    bool directory;
    u32 atime{}, permissions{};
    bool symlink{};
};

struct entry {
    str name;
    attrs info;
};

using listing = vec<entry>;
using directory_snapshot = std::shared_ptr<const listing>;

template<class Handle>
class read_cache {
    struct window {
        Handle owner{};
        u64 start{};
        vec<char> bytes;
        std::chrono::steady_clock::time_point expires;
    };
    arr<window, 8> windows{};
    size_t next{};

  public:
    bool copy(Handle owner, u64 offset, std::span<char> out) const {
        const auto now = std::chrono::steady_clock::now();
        for (const auto &[file, start, bytes, expires] : windows) {
            if (file != owner || offset < start || now >= expires)
                continue;
            const auto delta = offset - start;
            if (delta <= bytes.size() && out.size() <= bytes.size() - delta) {
                std::copy_n(bytes.data() + delta, out.size(), out.data());
                return true;
            }
        }
        return false;
    }

    void remember(Handle owner, u64 offset, std::span<const char> data) {
        if (data.size() < 4096 || data.size() > 128 * 1024)
            return;
        auto &block = windows[next++ % windows.size()];
        block.bytes.assign(data.begin(), data.end());
        block.owner = owner;
        block.start = offset;
        // Watch overflow, eviction and hard-link writes can all hide a change.
        block.expires = std::chrono::steady_clock::now() + std::chrono::seconds(1);
    }

    void forget(Handle owner) {
        for (auto &block : windows)
            if (block.owner == owner)
                block.owner = nullptr;
    }
};

// The session lease protects one LRU. Index keys borrow stable list storage.
// A negative LSTAT has no info. FSTAT keys live only until the handle closes.
class metadata_cache {
    using clock = std::chrono::steady_clock;
    struct node {
        str path;
        const void *handle;
        std::optional<attrs> info;
        directory_snapshot entries;
        clock::time_point expires;
        size_t bytes;
    };
    using nodes = std::list<node>;
    nodes recent;
    ankerl::unordered_dense::map<std::string_view, nodes::iterator> paths, directories;
    ankerl::unordered_dense::map<const void *, nodes::iterator> handles;
    size_t bytes{}, count{};

    void erase(nodes::iterator item) {
        if (item->entries) {
            count -= item->entries->size();
            directories.erase(item->path);
        } else if (item->handle)
            handles.erase(item->handle);
        else
            paths.erase(item->path);
        bytes -= item->bytes;
        recent.erase(item);
    }

    node *lookup(auto &index, auto key, clock::time_point now, bool promote = true) {
        auto it = index.find(key);
        if (it == index.end())
            return nullptr;
        auto item = it->second;
        if (now >= item->expires) {
            erase(item);
            return nullptr;
        }
        if (promote)
            recent.splice(recent.begin(), recent, item);
        return &*item;
    }

    void insert(std::string_view path, const void *handle, std::optional<attrs> info,
                directory_snapshot entries, clock::time_point now, bool speculative = false) {
        if (path.size() > 4096)
            return;
        const auto expiry = now + std::chrono::seconds(entries ? 5 : 1);
        size_t cost = sizeof(node) + path.size();
        if (entries) {
            if (auto it = directories.find(path); it != directories.end())
                erase(it->second);
            if (entries->size() > entry_limit)
                return;
            cost += sizeof(listing) + entries->capacity() * sizeof(entry);
            for (const auto &child : *entries)
                cost += child.name.size();
            if (cost > byte_limit)
                return;
            count += entries->size();
        } else if (handle)
            forget(handle);
        else if (auto it = paths.find(path); it != paths.end())
            erase(it->second);

        bytes += cost;
        recent.push_front({str(path), handle, info, entries, expiry, cost});
        auto item = recent.begin();
        if (speculative)
            recent.splice(recent.end(), recent, item);
        if (entries)
            directories.emplace(item->path, item);
        else if (handle)
            handles.emplace(handle, item);
        else
            paths.emplace(item->path, item);
        while (paths.size() + handles.size() > capacity || directories.size() > 128 ||
               count > entry_limit || bytes > byte_limit)
            erase(std::prev(recent.end()));
    }

  public:
    static constexpr size_t capacity = 4096, entry_limit = 32768, byte_limit = 32 * 1024 * 1024;
    metadata_cache() = default;
    metadata_cache(const metadata_cache &) = delete;
    metadata_cache &operator=(const metadata_cache &) = delete;

    void invalidate(str_view dir, bool include_parent = true) {
        for (auto it = recent.begin(); it != recent.end();) {
            auto item = it++;
            if (dir.empty() || (!item->handle &&
                (mount_subtree(dir, item->path) ||
                 (include_parent && item->entries && item->path == mount_parent(dir)))))
                erase(item);
        }
    }

    const std::optional<attrs> *find(std::string_view path, clock::time_point now = clock::now()) {
        auto item = lookup(paths, path, now);
        return item ? &item->info : nullptr;
    }

    void remember(std::string_view path, std::optional<attrs> info,
                  clock::time_point now = clock::now()) {
        insert(path, nullptr, info, {}, now);
    }

    directory_snapshot list(std::string_view path, clock::time_point now = clock::now(), bool promote = true) {
        auto item = lookup(directories, path, now, promote);
        return item ? item->entries : nullptr;
    }

    void remember_list(std::string_view path, directory_snapshot items,
                       clock::time_point now = clock::now(), bool speculative = false) {
        insert(path, nullptr, {}, std::move(items), now, speculative);
    }

    const attrs *file(const void *handle) {
        auto item = lookup(handles, handle, clock::now());
        return item ? &*item->info : nullptr;
    }

    void remember_file(const void *handle, attrs info) {
        insert({}, handle, info, {}, clock::now());
    }

    void forget(const void *handle) {
        if (auto it = handles.find(handle); it != handles.end())
            erase(it->second);
    }
};
} // namespace ssho
