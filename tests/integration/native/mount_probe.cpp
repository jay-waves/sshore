#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "mount_sftp.hpp"
#include "snappy_frame.hpp"
#include "stdio_stream.hpp"
#include <fstream>
#include <iostream>
#include <cerrno>
#include <stdexcept>

namespace ssho {
static void check_lru() {
    using namespace std::chrono_literals;
    metadata_cache cache;
    const auto now = std::chrono::steady_clock::now();
    for (size_t i = 0; i < metadata_cache::capacity; ++i)
        cache.remember(std::to_string(i), attrs{i, 0, false}, now);
    if (!cache.find("0", now))
        throw std::runtime_error("cache did not reach capacity");
    cache.remember("missing", {}, now);
    if (cache.find("1", now) || !cache.find("0", now) || !cache.find("2", now))
        throw std::runtime_error("wrong LRU eviction");
    cache.remember("missing", attrs{7, 0, false}, now + 500ms);
    const auto *updated = cache.find("missing", now + 1s);
    if (!updated || !*updated || (**updated).filesize != 7 || cache.find("0", now + 1s))
        throw std::runtime_error("incorrect cache update or expiry");
}

static void check_frames(const std::string &fixture) {
    std::ifstream input(fixture, std::ios::binary);
    std::string frame(std::istreambuf_iterator<char>{input}, {});
    std::string data(2 * 65536 + 23, '\0');
    if (!decode_snappy(frame, data))
        throw std::runtime_error("cannot decode Go Snappy stream");
    frame[14] ^= 1; // Corrupt the first checksum, leaving the payload intact.
    std::string scratch(data.size(), '\0');
    if (decode_snappy(frame, scratch) || decode_snappy(encode_snappy(data), std::span(scratch).first(1)))
        throw std::runtime_error("invalid checksum or output limit accepted");
    if (!configure_binary_stdio())
        throw std::runtime_error("cannot configure binary output");
    std::cout << encode_snappy(data);
}

// Exercise the same worker, authentication and request engine without a kernel mount.
int serve_mount(sftp_mount &remote, std::string fixture) {
    check_lru();
    std::vector<entry> items;
    attrs info{};
    if (remote.list("/", items) || remote.stat("/document", info) ||
        remote.stat("/missing", info) != -ENOENT || remote.stat("/missing", info) != -ENOENT)
        throw std::runtime_error("directory lookup failed");
    sftp_file file{};
    if (remote.open("/document", file))
        throw std::runtime_error("open failed");
    constexpr size_t block = 64 * 1024;
    std::vector<char> data(12 * block);
    const auto count = remote.read(file, 0, data.data(), data.size());
    if (count != 10 * block + 23)
        throw std::runtime_error("incorrect EOF: " + std::to_string(count));
    for (int i = 0; i < count; ++i)
        if (data[i] != static_cast<char>(i / block))
            throw std::runtime_error("out-of-order data");
    if (remote.read(file, block - 1, data.data(), 2) != 2 || data[0] != 0 || data[1] != 1)
        throw std::runtime_error("seek after EOF failed");
    if (remote.read(file, block, data.data(), block) != block ||
        remote.read(file, block + 3, data.data(), 2) != 2 || data[0] != 1 || data[1] != 1)
        throw std::runtime_error("cached subrange failed");
    remote.close(file);
    check_frames(fixture);
    return 0;
}
} // namespace ssho
