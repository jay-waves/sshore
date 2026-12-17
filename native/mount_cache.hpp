#pragma once

#include <ankerl/unordered_dense.h>
#include <chrono>
#include <cstdint>
#include <list>
#include <optional>
#include <string>
#include <string_view>

namespace ssho {
struct attrs {
    uint64_t filesize;
    uint32_t mtime;
    bool directory;
};

// The session lock protects both containers. List nodes own the path strings,
// so moving dense map entries never invalidates a path or a recency iterator.
class metadata_cache {
    using clock = std::chrono::steady_clock;
    struct node {
        std::string path;
        std::optional<attrs> info;
        clock::time_point expires;
    };
    std::list<node> recent;
    ankerl::unordered_dense::map<std::string_view, std::list<node>::iterator> index;

  public:
    static constexpr size_t capacity = 1024;
    metadata_cache() = default;
    metadata_cache(const metadata_cache &) = delete;
    metadata_cache &operator=(const metadata_cache &) = delete;

    // A null pointer is a miss. An empty optional caches ENOENT.
    const std::optional<attrs> *find(std::string_view path, clock::time_point now = clock::now()) {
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

    void remember(std::string_view path, std::optional<attrs> info,
                  clock::time_point now = clock::now()) {
        if (path.size() > 4096)
            return;
        const auto expires = now + std::chrono::seconds(1);
        if (auto it = index.find(path); it != index.end()) {
            auto item = it->second;
            item->info = info;
            item->expires = expires;
            recent.splice(recent.begin(), recent, item);
            return;
        }
        if (recent.size() == capacity) {
            index.erase(recent.back().path);
            recent.pop_back();
        }
        recent.push_front({std::string(path), info, expires});
        index.emplace(recent.front().path, recent.begin());
    }
};
} // namespace ssho
