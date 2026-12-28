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
    if (remote.stat("/item", info) || info.filesize)
        throw std::runtime_error("missing watch target");
    if (scenario == "watch-reset") {
        auto first = remote.list("/");
        auto next = remote.list("/");
        auto cached = remote.list("/");
        if (!first || !next || !cached || *first == *next || *next != *cached)
            throw std::runtime_error("incorrect listing cache after reset");
        return;
    }
    change_and_wait(remote, 1);
    if (remote.stat("/missing/file", info) != -ENOENT)
        throw std::runtime_error("missing path after watch rejection");
    fs::remove("item");
    auto until = timer::now() + 3s;
    while (remote.stat("/item", info) != -ENOENT) {
        if (timer::now() >= until) throw std::runtime_error("removal did not invalidate the tree");
        std::this_thread::sleep_for(5ms);
    }
    fs::create_directory("from");
    fs::create_directory("to");
    fs::create_directory("from/entry");
    remote.start_prefetch({});
    if (!remote.list("/from") || !remote.list("/to") ||
        remote.stat("/from/entry", info) || remote.stat("/to/entry", info) != -ENOENT)
        throw std::runtime_error("cannot prime rename caches");
    remote.stop_prefetch();
    const auto epoch = remote.metadata_epoch();
    fs::rename("from/entry", "to/entry");
    until = timer::now() + 3s;
    while (remote.stat("/from/entry", info) != -ENOENT || remote.stat("/to/entry", info) ||
           remote.metadata_epoch() == epoch) {
        if (timer::now() >= until)
            throw std::runtime_error("stale cross-directory rename");
        std::this_thread::sleep_for(2ms);
    }

    file_id file{};
    str buffer(2 << 20, 0);
    if (remote.open("/bulk", file) || remote.read(file, 0, buffer.data(), buffer.size()) != int(buffer.size()) ||
        !std::ranges::all_of(buffer, [](char c) { return c == 0; }))
        throw std::runtime_error("corrupt pipelined read after notification");
    remote.close(file);
}
} // namespace ssho
