#pragma once

#include "mount_sftp.hpp"
#include "mount_protocol.hpp"
#include <algorithm>
#include <chrono>
#include <condition_variable>
#include <filesystem>
#include <fstream>
#include <mutex>
#include <stop_token>
#include <thread>

namespace ssho {
struct sftp_mount::directory_prefetch {
    using clock = std::chrono::steady_clock;
    static constexpr usize limit = 10;
    static constexpr auto lifetime = std::chrono::days(30);
    sftp_mount &remote;
    std::filesystem::path history;
    hash_map<u64, std::chrono::sys_seconds> visits;
    std::mutex mutex;
    std::condition_variable_any ready;
    str parent;
    clock::time_point scheduled{};
    std::stop_source batch;
    vec<str> pending;
    arr<std::jthread, 4> workers;

    static auto now() {
        return std::chrono::floor<std::chrono::seconds>(std::chrono::system_clock::now());
    }

    directory_prefetch(sftp_mount &owner, const str &file) : remote(owner) {
        if (!file.empty()) {
            history = std::filesystem::path(std::u8string_view(
                reinterpret_cast<const char8_t *>(file.data()), file.size()));
            std::ifstream input(history);
            const auto today = now();
            u64 key;
            std::int64_t stamp;
            while (input >> key >> stamp) {
                std::chrono::sys_seconds time{std::chrono::seconds(stamp)};
                if (time <= today && time > today - lifetime)
                    visits[key] = time;
            }
        }
        for (auto &worker : workers)
            worker = std::jthread([this](std::stop_token stop) { run(stop); });
    }

    ~directory_prefetch() {
        batch.request_stop();
        for (auto &worker : workers)
            worker.request_stop();
        for (auto &worker : workers)
            worker.join();
        if (history.empty() || visits.empty())
            return;
        std::error_code ec;
        std::filesystem::create_directories(history.parent_path(), ec);
        std::ofstream output(history);
        const auto cutoff = now() - lifetime;
        for (auto [key, time] : visits)
            if (time > cutoff)
                output << key << ' ' << time.time_since_epoch().count() << '\n';
    }

    void schedule(const str &path, const listing &items) {
        std::lock_guard lock(mutex);
        const auto start = clock::now();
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
        ready.notify_all();
    }

    void run(std::stop_token stop) {
        std::unique_lock lock(mutex);
        while (ready.wait(lock, stop, [&] { return !pending.empty(); })) {
            if (stop.stop_requested())
                return;
            auto token = batch.get_token();
            auto path = std::move(pending.back());
            pending.pop_back();
            lock.unlock();
            try {
                (void)remote.load_list(path, token);
            } catch (const std::exception &) {
                // A speculative failure must not terminate the mount.
            }
            lock.lock();
        }
    }
};
} // namespace ssho
