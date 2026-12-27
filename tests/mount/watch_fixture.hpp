#pragma once
#include "mount_client.hpp"
#include <chrono>
#include <filesystem>
#include <stdexcept>
#include <thread>

namespace ssho {
inline void change_and_wait(mount_client &remote, usize size) {
    // A local write bypasses RPC and must invalidate the cached attributes.
    std::filesystem::resize_file("item", size);
    using namespace std::chrono_literals;
    using timer = std::chrono::steady_clock;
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
} // namespace ssho
