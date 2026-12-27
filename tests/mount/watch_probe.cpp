#include "watch_fixture.hpp"
#include <algorithm>
#include <chrono>
#include <filesystem>
#include <stdexcept>
#include <thread>

namespace ssho {
namespace fs = std::filesystem;
using namespace std::chrono_literals;
using timer = std::chrono::steady_clock;

void probe_watch(mount_client &remote, str_view scenario) {
    attrs info{};
    if (remote.stat("/item", info) || info.filesize || !remote.metrics().watch_acks)
        throw std::runtime_error("missing directory subscription");
    if (scenario == "watch-reset") {
        // The carrier inserts a reset immediately before the first directory reply.
        if (!remote.list("/") || !remote.metrics().resets || !remote.list("/") ||
            remote.metrics().list_hits || !remote.list("/") || remote.metrics().list_hits != 1)
            throw std::runtime_error("late directory reply survived reset");
        return;
    }
    // Verify idle delivery before starting any further RPC requests.
    change_and_wait(remote, 1);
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

    file_handle_ptr file{};
    str buffer(2 << 20, 0);
    if (remote.open("/bulk", file) || remote.read(file, 0, buffer.data(), buffer.size()) != int(buffer.size()) ||
        !std::ranges::all_of(buffer, [](char c) { return c == 0; }))
        throw std::runtime_error("corrupt pipelined read after notification");
    remote.close(file);
}
} // namespace ssho
