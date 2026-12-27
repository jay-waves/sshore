#include "mount_protocol.hpp"
#include "mount_sftp.hpp"
#include <algorithm>
#include <atomic>
#include <chrono>
#include <filesystem>
#include <iostream>
#include <stdexcept>
#include <thread>

namespace ssho {
namespace fs = std::filesystem;
namespace {
using namespace std::chrono_literals;
using timer = std::chrono::steady_clock;

void change(sftp_mount &remote, usize size) {
    // Go runs the probe in a disposable export. A local write bypasses SFTP.
    fs::resize_file("item", size);
    const auto until = timer::now() + 3s;
    attrs info{};
    do {
        if (remote.stat("/item", info))
            throw std::runtime_error("stat after external write failed");
        if (info.filesize == size)
            return;
        std::this_thread::sleep_for(2ms);
    } while (timer::now() < until);
    throw std::runtime_error("stale watch metadata");
}
} // namespace

void probe_watch(sftp_mount &remote, str_view scenario, usize count) {
    if (scenario == "watch-ack") {
        for (usize i = 0; i < std::min(count, watch_limit + 1); ++i)
            fs::create_directory(std::to_string(i));
    }
    attrs info{};
    if (scenario.starts_with("watch") &&
        (remote.stat("/item", info) || info.filesize || !remote.metrics().watch_acks))
        throw std::runtime_error("missing directory subscription");
    if (scenario == "watch-reset") {
        // The carrier inserts a reset immediately before the first directory reply.
        if (!remote.list("/") || !remote.metrics().resets || !remote.list("/") ||
            remote.metrics().list_hits || !remote.list("/") || remote.metrics().list_hits != 1)
            throw std::runtime_error("late directory reply survived reset");
        return;
    }
    if (scenario == "watch") {
        // Verify idle delivery before starting any further SFTP requests.
        change(remote, 1);
        if (!remote.metrics().changes || remote.stat("/missing/file", info) != -ENOENT ||
            !remote.metrics().watch_errors)
            throw std::runtime_error("missing notification or rejected watch");
        fs::remove("item");
        auto until = timer::now() + 3s;
        while (!remote.metrics().resets && timer::now() < until) {
            std::this_thread::sleep_for(5ms);
            remote.stat("/item", info);
        }
        if (!remote.metrics().resets || remote.stat("/item", info) != -ENOENT)
            throw std::runtime_error("removal did not invalidate the tree");
        fs::create_directory("from");
        fs::create_directory("to");
        fs::create_directory("from/entry");
        remote.start_prefetch({});
        if (!remote.list("/from") || !remote.list("/to") ||
            remote.stat("/from/entry", info) || remote.stat("/to/entry", info) != -ENOENT)
            throw std::runtime_error("cannot prime rename caches");
        remote.stop_prefetch();
        const auto changes = remote.metrics().changes;
        fs::rename("from/entry", "to/entry");
        until = timer::now() + 3s;
        while (remote.stat("/from/entry", info) != -ENOENT || remote.stat("/to/entry", info) ||
               remote.metrics().changes == changes) {
            if (timer::now() >= until)
                throw std::runtime_error("stale cross-directory rename");
            std::this_thread::sleep_for(2ms);
        }
    }

    sftp_file file{};
    if (remote.open("/bulk", file))
        throw std::runtime_error("cannot open bulk file after watch");
    str buffer(2 << 20, 0);
    auto read = [&] { return remote.read(file, 0, buffer.data(), buffer.size()) == int(buffer.size()); };
    if (scenario == "watch") {
        if (!read() || !std::ranges::all_of(buffer, [](char c) { return c == 0; }))
            throw std::runtime_error("corrupt pipelined read after notification");
        remote.close(file);
        return;
    }

    std::atomic<usize> bytes{};
    std::atomic_bool failed{};
    std::jthread download([&](std::stop_token stop) {
        while (!stop.stop_requested()) {
            if (!read()) {
                failed = true;
                return;
            }
            bytes += buffer.size();
        }
    });
    while (!bytes && !failed)
        std::this_thread::sleep_for(1ms);
    const auto initial = bytes.load();
    vec<i64> samples;
    samples.reserve(count);
    const auto start = timer::now();
    for (usize i = 0; i < count; ++i) {
        const auto before = timer::now();
        if (scenario == "watch-ack") {
            // Rotate past the subscription limit to force a new watch each time.
            auto path = "/" + std::to_string(i % (watch_limit + 1)) + "/absent";
            if (remote.stat(path, info) != -ENOENT)
                throw std::runtime_error("unexpected watch target");
        } else if (scenario == "stat") {
            if (remote.stat("/item", info) || info.filesize != 14)
                throw std::runtime_error("incorrect file size");
        } else if (scenario == "readdir") {
            auto entries = remote.list("/");
            if (!entries || (*entries)->size() != 2)
                throw std::runtime_error("incorrect listing");
        } else if (scenario == "open-small-read") {
            sftp_file small{};
            char data[14]{};
            if (remote.open("/item", small) || remote.read(small, 0, data, sizeof(data)) != 14 ||
                str_view(data, 14) != "short document")
                throw std::runtime_error("invalid small read");
            remote.close(small);
        } else if (scenario == "watch-change") {
            change(remote, i + 1);
        } else {
            throw std::runtime_error("unknown benchmark");
        }
        samples.push_back(std::chrono::duration_cast<std::chrono::nanoseconds>(timer::now() - before).count());
    }
    const auto elapsed = timer::now() - start;
    const auto transferred = bytes.load() - initial;
    download.request_stop();
    download.join();
    remote.close(file);
    const auto &stats = remote.metrics();
    if (failed || stats.watch_errors ||
        (scenario == "watch-ack" && stats.watch_acks < count + 1) ||
        (scenario == "watch-change" && stats.changes < count))
        throw std::runtime_error("incomplete native watch benchmark");
    std::ranges::sort(samples);
    std::cerr << std::chrono::duration_cast<std::chrono::nanoseconds>(elapsed).count()
              << ' ' << samples[(50 * count - 1) / 100] << ' ' << samples[(95 * count - 1) / 100]
              << ' ' << samples[(99 * count - 1) / 100] << ' ' << transferred << '\n';
}
} // namespace ssho
