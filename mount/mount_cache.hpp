#pragma once

#include "mount_protocol.hpp"
#include "mount_types.hpp"
#include <algorithm>
#include <span>
#include <stop_token>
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

template<class Handle>
class read_cache {
    static constexpr size_t limit = transfer_block;
    struct window {
        Handle owner{};
        str watch;
        u64 start{};
        vec<char> bytes;
        steady_clock::time_point expires;
        opt<size_t> consumed; // Writable windows only serve the next unread byte.
    };
    arr<window, 8> windows{};
    size_t next{};

    window &insert(Handle owner, u64 offset, opt<size_t> consumed = {},
                   steady_clock::time_point expires = {}) {
        auto &block = windows[next++ % windows.size()];
        block.owner = owner;
        block.watch.clear();
        block.start = offset;
        block.consumed = consumed;
        // External writers bypass local invalidation. Bound the lifetime of
        // unread bytes without extending it on cache hits.
        block.expires = consumed ? expires : steady_clock::now() + std::chrono::seconds(1);
        return block;
    }

  public:
    bool copy(Handle owner, u64 offset, std::span<char> out) {
        const auto now = steady_clock::now();
        for (auto &[file, watch, start, bytes, expires, consumed] : windows) {
            if (file != owner || offset < start || now >= expires)
                continue;
            const auto delta = offset - start;
            if (consumed && delta != *consumed) continue;
            if (delta <= bytes.size() && out.size() <= bytes.size() - delta) {
                std::copy_n(bytes.data() + delta, out.size(), out.data());
                if (consumed) *consumed += out.size();
                return true;
            }
        }
        return false;
    }

    size_t read_size(Handle owner, u64 offset, size_t requested) const {
        if (requested < 4096 || requested >= limit) return requested;
        const auto now = steady_clock::now();
        for (const auto &[file, watch, start, bytes, expires, consumed] : windows) {
            const auto length = consumed.value_or(bytes.size());
            if (file != owner || now >= expires || offset <= start || offset - start != length)
                continue;
            // Grow faster only after a writable stream has consumed a full
            // prefetch within the first quarter of its lease.
            const bool fast = consumed && length == bytes.size() &&
                              (expires - now) * 4 > read_lease * 3;
            return std::max(requested, std::min(limit, length * (fast ? 4 : 2)));
        }
        return requested;
    }

    void remember(Handle owner, u64 offset, std::span<const char> data, str_view watch = {}) {
        if (data.empty() || data.size() > limit)
            return;
        auto &block = insert(owner, offset);
        block.watch = watch;
        block.bytes.assign(data.begin(), data.end());
    }

    // Keep the in-flight buffer private even if a short read yields the session.
    vec<char> take_buffer(size_t size) {
        auto &block = windows[next % windows.size()];
        block.owner = {};
        auto bytes = std::move(block.bytes);
        bytes.resize(size);
        return bytes;
    }

    void publish(Handle owner, u64 offset, vec<char> bytes, opt<size_t> consumed = {},
                 steady_clock::time_point expires = steady_clock::now() + read_lease, str_view watch = {}) {
        if (consumed) forget(owner);
        auto &block = insert(owner, offset, consumed, expires);
        block.watch = watch;
        block.bytes = std::move(bytes);
    }

    void observe(Handle owner, u64 offset, size_t delivered) {
        forget(owner);
        if (delivered < limit)
            insert(owner, offset, delivered, steady_clock::now() + read_lease).bytes.clear();
    }

    void clear() {
        for (auto &block : windows) block.owner = {};
    }

    void invalidate(str_view dir) {
        for (auto &block : windows)
            if (mount_subtree(dir, block.watch)) block.owner = {};
    }

    void forget(Handle owner) {
        for (auto &block : windows)
            if (block.owner == owner)
                block.owner = {};
    }
};

// The session lease protects one LRU. Index keys borrow stable list storage.
// A qid path identifies an inode only within one attachment. Version is a hint.
using inode_key = std::pair<u64, u64>; // attachment fid, qid.path
class metadata_cache {
    struct node {
        str path;
        inode_key key;
        opt<attrs> info;
        directory_snapshot entries;
        steady_clock::time_point expires;
        size_t bytes;
    };
    using nodes = std::list<node>;
    nodes recent;
    ankerl::unordered_dense::map<std::string_view, nodes::iterator> paths, directories;
    ankerl::unordered_dense::map<inode_key, nodes::iterator> inodes;
    size_t bytes{}, count{};

    void erase(nodes::iterator item) {
        if (item->entries) {
            count -= item->entries->size();
            directories.erase(item->path);
        } else if (item->key.first)
            inodes.erase(item->key);
        else
            paths.erase(item->path);
        bytes -= item->bytes;
        recent.erase(item);
    }

    node *lookup(auto &index, auto key, steady_clock::time_point now, bool promote = true) {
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

    void insert(std::string_view path, inode_key key, opt<attrs> info,
                directory_snapshot entries, steady_clock::time_point now, bool speculative = false) {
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
        } else if (key.first)
            forget(key);
        else if (auto it = paths.find(path); it != paths.end())
            erase(it->second);

        bytes += cost;
        recent.push_front({str(path), key, info, entries, expiry, cost});
        auto item = recent.begin();
        if (speculative)
            recent.splice(recent.end(), recent, item);
        if (entries)
            directories.emplace(item->path, item);
        else if (key.first)
            inodes.emplace(key, item);
        else
            paths.emplace(item->path, item);
        while (paths.size() + inodes.size() > capacity || directories.size() > 128 ||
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
            if (item->path.empty() || mount_subtree(dir, item->path) ||
                (include_parent && item->entries && item->path == mount_parent(dir)))
                erase(item);
        }
    }

    const opt<attrs> *find(std::string_view path, steady_clock::time_point now = steady_clock::now()) {
        auto item = lookup(paths, path, now);
        return item ? &item->info : nullptr;
    }

    void remember(std::string_view path, opt<attrs> info,
                  steady_clock::time_point now = steady_clock::now()) {
        insert(path, {}, info, {}, now);
    }

    directory_snapshot list(std::string_view path, steady_clock::time_point now = steady_clock::now(),
                            bool promote = true, inode_key key = {}) {
        auto item = lookup(directories, path, now, promote);
        return item && item->key == key ? item->entries : nullptr;
    }

    void remember_list(std::string_view path, directory_snapshot items,
                       steady_clock::time_point now = steady_clock::now(), bool speculative = false,
                       inode_key key = {}) {
        insert(path, key, {}, std::move(items), now, speculative);
    }

    const attrs *inode(inode_key key) {
        auto item = lookup(inodes, key, steady_clock::now());
        return item ? &*item->info : nullptr;
    }

    void remember_inode(inode_key key, attrs info, str_view watch = {}) {
        // A shared inode reached through different parents must observe either WATCH.
        if (auto it = inodes.find(key); it != inodes.end() && it->second->path != watch)
            watch = {};
        insert(watch, key, info, {}, steady_clock::now());
    }

    void forget(inode_key key) {
        if (auto it = inodes.find(key); it != inodes.end())
            erase(it->second);
    }
};
// Only the caller holding session admission publishes or invalidates cached data.
struct mount_cache {
    metadata_cache metadata;
    u64 generation{}, read_version{};
    filesystem_space volume{};
    steady_clock::time_point volume_expires{};
    read_cache<u64> reads;

    void invalidate(str_view wire, bool include_parent = true) {
        ++generation;
        metadata.invalidate(wire, include_parent);
        reads.invalidate(wire);
        volume_expires = {};
    }

    // Both inline OPENAT data and READ fragments cross the same publication boundary.
    bool can_publish(u64 epoch, bool writable, u64 version, steady_clock::time_point expiry) {
        if (epoch != generation) return false;
        if (!writable) return true;
        if (!version || version < read_version) return false;
        if (version != read_version) {
            reads.clear();
            read_version = version;
        }
        return steady_clock::now() < expiry;
    }

    void invalidate_reads() {
        // Commit once at completion, including partial failure. Aliases share
        // this epoch so an overlapping read cannot publish after the write.
        ++generation;
        reads.clear();
    }
};

// The prefetch workers protect selection and dequeue. No I/O runs here.
class directory_prefetch {
    static constexpr usize limit = 10;
    static constexpr auto lifetime = std::chrono::days(30);
    hash_map<u64, std::chrono::sys_seconds> visits;
    str parent;
    steady_clock::time_point scheduled{};
    std::stop_source batch;
    vec<str> pending;

    static auto now() {
        return std::chrono::floor<std::chrono::seconds>(std::chrono::system_clock::now());
    }

public:
    bool empty() const { return pending.empty(); }
    void cancel() { batch.request_stop(); }
    std::pair<str, std::stop_token> take() {
        auto path = std::move(pending.back());
        pending.pop_back();
        return {std::move(path), batch.get_token()};
    }

    void schedule(const str &path, const listing &items) {
        const auto start = steady_clock::now();
        if (parent == path && start - scheduled < std::chrono::seconds(5))
            return;
        batch.request_stop();
        batch = std::stop_source{};
        pending.clear();
        parent = path;
        scheduled = start;
        const auto time = now();
        const ankerl::unordered_dense::hash<str> hash{};
        if (path != "/")
            visits[hash(path)] = time;

        // Large directories speculate only on previously visited children.
        struct candidate {
            std::chrono::sys_seconds last;
            str name;
        };
        vec<candidate> best;
        const auto prefix = path.ends_with('/') ? path : path + '/';
        usize visible{};
        for (const auto &[name, info] : items) {
            if (!info.directory || info.symlink || name.starts_with('.'))
                continue;
            auto child = prefix + name;
            if (!valid_export_path(child))
                continue;
            ++visible;
            auto it = visits.find(hash(child));
            std::chrono::sys_seconds last{};
            if (it != visits.end() && it->second > time - lifetime)
                last = it->second;
            if (visible > limit && last == std::chrono::sys_seconds{})
                continue;
            candidate next{last, std::move(child)};
            auto pos = std::ranges::lower_bound(best, next, [](const candidate &a, const candidate &b) {
                return a.last != b.last ? a.last > b.last : a.name < b.name;
            });
            best.insert(pos, std::move(next));
            if (best.size() > limit)
                best.pop_back();
        }
        for (auto it = best.rbegin(); it != best.rend(); ++it)
            if (visible <= limit || it->last != std::chrono::sys_seconds{})
                pending.push_back(std::move(it->name));
    }
};
} // namespace ssho
