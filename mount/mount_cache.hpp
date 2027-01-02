#pragma once

#include "mount_protocol.hpp"
#include "mount_types.hpp"
#include <algorithm>
#include <span>
#include <stop_token>
#include <ankerl/unordered_dense.h>
#include <chrono>
#include <list>
#include <map>
#include <cerrno>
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

using inode_key = std::pair<u64, u64>;

template<class Handle>
class read_cache {
    static constexpr size_t limit = transfer_block;
    struct window {
        Handle owner{};
        inode_key key{};
        u64 start{};
        vec<char> bytes;
        steady_clock::time_point expires;
        size_t consumed{};
        bool eof{};
    };
    arr<window, 8> windows{};
    size_t next{};

    window &insert(Handle owner, u64 offset, size_t consumed = 0,
                   steady_clock::time_point expires = {}) {
        auto &block = windows[next++ % windows.size()];
        block.owner = owner;
        block.key = {};
        block.start = offset;
        block.consumed = consumed;
        block.eof = false;
        // External writers bypass local invalidation. Bound the lifetime of
        // unread bytes without extending it on cache hits.
        block.expires = expires;
        return block;
    }

  public:
    opt<size_t> copy(Handle owner, u64 offset, std::span<char> out) {
        const auto now = steady_clock::now();
        for (auto &[file, key, start, bytes, expires, consumed, eof] : windows) {
            if (file != owner || offset < start || now >= expires)
                continue;
            const auto delta = offset - start;
            if (consumed && delta != consumed) continue;
            if (delta > bytes.size()) continue;
            const auto available = bytes.size() - size_t(delta);
            if (out.size() > available && !eof) continue;
            const auto n = std::min(out.size(), available);
            if (n) std::copy_n(bytes.data() + delta, n, out.data());
            consumed = size_t(delta) + n;
            return n;
        }
        return {};
    }

    size_t read_size(Handle owner, u64 offset, size_t requested) const {
        if (requested < 4096 || requested >= limit) return requested;
        const auto now = steady_clock::now();
        for (const auto &[file, key, start, bytes, expires, consumed, eof] : windows) {
            if (file != owner || now >= expires || offset <= start || offset - start != consumed)
                continue;
            // Grow faster only after a stream has consumed a full
            // prefetch within the first quarter of its lease.
            const bool fast = consumed == bytes.size() &&
                              (expires - now) * 4 > read_lease * 3;
            return std::max(requested, std::min(limit, consumed * (fast ? 4 : 2)));
        }
        return requested;
    }

    // Keep the in-flight buffer private even if a short read yields the session.
    vec<char> take_buffer(size_t size) {
        auto &block = windows[next % windows.size()];
        block.owner = {};
        auto bytes = std::move(block.bytes);
        bytes.resize(size);
        return bytes;
    }

    void publish(Handle owner, u64 offset, vec<char> bytes, size_t consumed = 0,
                 steady_clock::time_point expires = steady_clock::now() + read_lease,
                 inode_key key = {}, bool eof = false) {
        forget(owner);
        auto &block = insert(owner, offset, consumed, expires);
        block.key = key;
        block.eof = eof;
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

    void invalidate(inode_key key) {
        for (auto &block : windows)
            if (block.key == key) block.owner = {};
    }

    void forget(Handle owner) {
        for (auto &block : windows)
            if (block.owner == owner)
                block.owner = {};
    }
};

// Only the session owner publishes results. Names belong to a parent object,
// never to the fid used to reach it. A qid is local to one attachment.
struct named_object {
    inode_key base;
    str_view path;
};

class mount_cache {
    using time_point = steady_clock::time_point;
  public:
    static constexpr auto lifetime = std::chrono::milliseconds(100);
    static constexpr size_t capacity = 4096, entry_limit = 32768, byte_limit = 32 * 1024 * 1024;

    // Build outside session admission. The immutable listing owns every borrowed name.
    struct directory_index {
        directory_snapshot items;
        ankerl::unordered_dense::map<str_view, const attrs *> children;
        size_t bytes{};
        time_point expires;
        u64 epoch;

        directory_index(directory_snapshot snapshot, time_point now, u64 generation)
            : items(std::move(snapshot)), expires(now + lifetime), epoch(generation) {
            if (items->size() > entry_limit) return;
            bytes = sizeof(directory_index) + sizeof(listing) + items->capacity() * sizeof(entry);
            children.reserve(items->size());
            for (const auto &child : *items) {
                bytes += child.name.size();
                children.emplace(child.name, &child.info);
            }
            bytes += children.values().capacity() * sizeof(decltype(children)::value_type)
                   + children.bucket_count() * sizeof(decltype(children)::bucket_type);
        }
    };

    u64 generation{}, read_version{};
    filesystem_space volume{};
    time_point volume_expires{};
    read_cache<u64> reads;

  private:
    struct binding {
        opt<u64> target; // Empty is a negative lookup, qid.path zero is valid.
        time_point expires;
    };
    struct object {
        inode_key key;
        opt<attrs> info;
        time_point expires{};
        std::map<str, binding, std::less<>> names;
        std::unique_ptr<directory_index> listing;
    };
    std::list<object> recent;
    std::map<inode_key, std::list<object>::iterator> objects;
    size_t names{}, bytes{}, entries{}, directories{};

    void drop_listing(object &obj) {
        if (!obj.listing) return;
        bytes -= obj.listing->bytes;
        entries -= obj.listing->items->size();
        --directories;
        obj.listing.reset();
    }

    void drop_names(object &obj) {
        names -= obj.names.size();
        for (const auto &[name, value] : obj.names) bytes -= name.size();
        obj.names.clear();
        drop_listing(obj);
    }

    void trim() {
        while (objects.size() > capacity || names > capacity || bytes > byte_limit ||
               entries > entry_limit || directories > 128) {
            auto &obj = recent.back();
            drop_names(obj);
            objects.erase(obj.key);
            recent.pop_back();
        }
    }

    object *find(inode_key key, bool promote = true) {
        auto it = objects.find(key);
        if (it == objects.end()) return nullptr;
        if (promote) recent.splice(recent.begin(), recent, it->second);
        return &*it->second;
    }

    object &get(inode_key key) {
        if (auto obj = find(key)) return *obj;
        recent.emplace_front().key = key;
        objects.emplace(key, recent.begin());
        return recent.front();
    }

    directory_index *live_listing(object &obj, time_point now) {
        if (obj.listing && (obj.listing->epoch != generation || now >= obj.listing->expires))
            drop_listing(obj);
        return obj.listing.get();
    }

    // Resolve a component without ever turning a qid into a wire handle.
    opt<binding> lookup(inode_key parent, str_view name, time_point now) {
        auto obj = find(parent);
        if (!obj) return {};
        auto it = obj->names.find(name);
        if (it != obj->names.end() && now < it->second.expires) return it->second;
        auto dir = live_listing(*obj, now);
        if (!dir) return {};
        auto child = dir->children.find(name);
        if (child == dir->children.end()) return {};
        const auto info = *child->second;
        const auto expires = dir->expires;
        // Materialize only visited objects. A listing never extends an attribute lease.
        inode_key key{parent.first, info.id.path};
        if (!find(key)) {
            auto &target = get(key);
            target.info = info;
            target.expires = expires;
            trim();
        }
        bind({parent, name}, info.id.path, expires - lifetime);
        return binding{info.id.path, expires};
    }

    static str_view component(str_view &path) {
        auto name = path.substr(0, path.find('/'));
        path.remove_prefix(name.size());
        if (path.starts_with('/')) path.remove_prefix(1);
        return name;
    }

  public:
    mount_cache() = default;
    mount_cache(const mount_cache &) = delete;
    mount_cache &operator=(const mount_cache &) = delete;

    opt<inode_key> resolve(named_object ref, time_point now = steady_clock::now()) {
        while (!ref.path.empty()) {
            auto child = lookup(ref.base, component(ref.path), now);
            if (!child || !child->target) return {};
            ref.base.second = *child->target;
        }
        return ref.base;
    }

    opt<named_object> parent(named_object ref, time_point now = steady_clock::now()) {
        if (ref.path.empty()) return {};
        auto slash = ref.path.rfind('/');
        if (slash == ref.path.npos) return ref;
        auto key = resolve({ref.base, ref.path.substr(0, slash)}, now);
        if (!key) return {};
        return named_object{*key, ref.path.substr(slash + 1)};
    }

    void bind(named_object edge, opt<u64> target, time_point now = steady_clock::now()) {
        if (edge.path.empty() || edge.path == "." || edge.path == ".." ||
            edge.path.size() > 4096 || edge.path.contains('/')) return;
        auto &dir = get(edge.base);
        auto [it, added] = dir.names.insert_or_assign(str(edge.path), binding{target, now + lifetime});
        if (added) {
            ++names;
            bytes += edge.path.size();
        }
        trim();
    }

    void walk(named_object ref, std::span<const qid> steps) {
        const auto now = steady_clock::now();
        for (auto id : steps) {
            auto name = component(ref.path);
            if (name.empty() || name == "..") break;
            bind({ref.base, name}, id.path, now);
            ref.base.second = id.path;
        }
    }

    void remember(inode_key key, const attrs &info, time_point now = steady_clock::now()) {
        auto &obj = get(key);
        obj.info = info;
        obj.expires = now + lifetime;
        trim();
    }

    void publish(named_object ref, const attrs &info) {
        const auto now = steady_clock::now();
        if (auto edge = parent(ref, now)) bind(*edge, info.id.path, now);
        remember({ref.base.first, info.id.path}, info, now);
    }

    const attrs *attributes(inode_key key, time_point now = steady_clock::now(), bool handle = false) {
        auto obj = find(key);
        if (!obj || !obj->info || now >= obj->expires) return nullptr;
        if (handle && now >= obj->expires - lifetime + read_lease) return nullptr;
        return &*obj->info;
    }

    opt<int> stat(named_object ref, attrs &info, time_point now = steady_clock::now()) {
        auto key = ref.base;
        if (!ref.path.empty()) {
            auto edge = parent(ref, now);
            if (!edge) return {};
            auto child = lookup(edge->base, edge->path, now);
            if (!child) return {};
            if (!child->target) return -ENOENT;
            key.second = *child->target;
        }
        auto hit = attributes(key, now);
        if (!hit) return {};
        info = *hit;
        return 0;
    }

    directory_snapshot list(inode_key key, time_point now, bool promote = true) {
        auto obj = find(key, promote);
        auto dir = obj ? live_listing(*obj, now) : nullptr;
        return dir ? dir->items : nullptr;
    }

    void remember_list(inode_key key, std::unique_ptr<directory_index> index, bool speculative = false) {
        if (index->epoch != generation || index->items->size() > entry_limit || index->bytes > byte_limit)
            return;
        auto &obj = get(key);
        drop_names(obj);
        bytes += index->bytes;
        entries += index->items->size();
        ++directories;
        obj.listing = std::move(index);
        if (speculative) recent.splice(recent.end(), recent, recent.begin());
        trim();
    }

    void forget(named_object edge) {
        auto obj = find(edge.base);
        if (!obj) return;
        obj->info.reset();
        drop_listing(*obj);
        if (auto it = obj->names.find(edge.path); it != obj->names.end()) {
            bytes -= it->first.size();
            --names;
            obj->names.erase(it);
        }
    }

    void changed() {
        ++generation;
        volume_expires = {};
    }

    void modified(inode_key key) {
        changed();
        if (auto obj = find(key)) obj->info.reset();
        reads.invalidate(key);
    }

    void notified(named_object ref) {
        // A directory notification says which parent changed, not which child.
        const auto key = resolve(ref);
        if (!key) return invalidate();
        changed();
        auto dir = find(*key);
        if (!dir) return;
        for (const auto &[name, edge] : dir->names) {
            if (!edge.target) continue;
            inode_key child{key->first, *edge.target};
            if (auto obj = find(child, false)) obj->info.reset();
            reads.invalidate(child);
        }
        dir->info.reset();
        drop_names(*dir);
    }

    void invalidate() {
        changed();
        objects.clear();
        recent.clear();
        bytes = names = entries = directories = 0;
        reads.clear();
    }

    bool can_publish(u64 epoch, u64 version, time_point expiry) {
        if (epoch != generation || !version || version < read_version) return false;
        if (version != read_version) {
            if (read_version) invalidate_reads();
            read_version = version;
        }
        return steady_clock::now() < expiry;
    }

    void invalidate_reads() {
        changed();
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
    usize size() const { return pending.size(); }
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
