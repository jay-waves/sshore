#pragma once

#include "types.hpp"
#include <algorithm>
#include <span>
#include <ankerl/unordered_dense.h>
#include <chrono>
#include <list>
#include <optional>
#include <string_view>
#include <utility>

namespace ssho {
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

template<class Handle>
class read_cache {
    struct window {
        Handle owner{};
        u64 start{};
        vec<char> bytes;
    };
    arr<window, 8> windows{};
    size_t next{};

  public:
    bool copy(Handle owner, u64 offset, std::span<char> out) const {
        for (const auto &[file, start, bytes] : windows) {
            if (file != owner || offset < start)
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
    }

    void forget(Handle owner) {
        for (auto &block : windows)
            if (block.owner == owner)
                block.owner = nullptr;
    }
};

// The session lock protects both containers. List nodes own the path strings,
// so moving dense map entries never invalidates a path or a recency iterator.
template<class Value, size_t Capacity>
class path_cache {
    using clock = std::chrono::steady_clock;
    struct node {
        str path;
        Value info;
        clock::time_point expires;
    };
    using nodes = std::list<node>;
    nodes recent;
    ankerl::unordered_dense::map<std::string_view, typename nodes::iterator> index;

  public:
    static constexpr size_t capacity = Capacity;
    path_cache() = default;
    path_cache(const path_cache &) = delete;
    path_cache &operator=(const path_cache &) = delete;

    const Value *find(std::string_view path, clock::time_point now = clock::now()) {
        auto it = index.find(path);
        if (it == index.end())
            return nullptr;
        auto item = it->second;
        if (now >= item->expires) {
            index.erase(it);
            recent.erase(item);
            return nullptr;
        }
        recent.splice(recent.begin(), recent, item);
        return &item->info;
    }

    void remember(std::string_view path, Value info,
                  clock::time_point now = clock::now()) {
        if (path.size() > 4096)
            return;
        const auto expires = now + std::chrono::seconds(1);
        if (auto it = index.find(path); it != index.end()) {
            auto item = it->second;
            item->info = std::move(info);
            item->expires = expires;
            recent.splice(recent.begin(), recent, item);
            return;
        }
        if (recent.size() == capacity) {
            index.erase(recent.back().path);
            recent.pop_back();
        }
        recent.push_front({str(path), std::move(info), expires});
        index.emplace(recent.front().path, recent.begin());
    }
};
// A missing metadata entry and a cached ENOENT are distinct.
using metadata_cache = path_cache<std::optional<attrs>, 1024>;
using directory_cache = path_cache<listing, 16>;
} // namespace ssho
