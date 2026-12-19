#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "mount_sftp.hpp"
#include "snappy_frame.hpp"
#include "stdio_stream.hpp"
#include <cstdlib>
#include <fstream>
#include <format>
#include <fcntl.h>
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

    metadata_cache directories;
    auto large = std::make_shared<listing>(metadata_cache::entry_limit);
    directories.remember_list("/", large, now);
    if (directories.list("/", now + 4s) != large)
        throw std::runtime_error("large directory expired early");
    directories.remember_list("/next", std::make_shared<listing>(1), now + 4s);
    if (directories.list("/", now + 4s) || !directories.list("/next", now + 4s) ||
        directories.list("/next", now + 9s))
        throw std::runtime_error("directory budget or expiry failed");
    directories.remember_list("/", std::make_shared<listing>(metadata_cache::entry_limit + 1), now);
    if (directories.list("/", now))
        throw std::runtime_error("oversized directory cached");
    directories.remember_file(&cache, attrs{42, 0, false});
    if (!directories.file(&cache) || directories.file(&directories))
        throw std::runtime_error("wrong handle identity");
    directories.forget(&cache);
    if (directories.file(&cache))
        throw std::runtime_error("closed handle cached");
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
static void check_writes(sftp_mount &remote) {
    sftp_file file{};
    attrs info{};
    if (remote.mkdir("/scratch", 0700) ||
        remote.open("/result", file, O_CREAT | O_EXCL | O_RDWR, 0600))
        throw std::runtime_error("exclusive creation failed");
    // Exceed libssh's default write limit, then overwrite inside a previously read window.
    std::string data(3 * 256 * 1024 + 1, 'a');
    std::string window(4096, 0);
    bool ok = remote.write(file, 0, data.data(), data.size()) == int(data.size()) &&
              !remote.fstat(file, info) && info.filesize == data.size() &&
              remote.read(file, 1, window.data(), window.size()) == int(window.size()) &&
              remote.write(file, 1, "XY", 2) == 2 &&
              remote.read(file, 1, window.data(), 2) == 2 && window.starts_with("XY") &&
              !remote.truncate(nullptr, 5, file) &&
              !remote.fstat(file, info) && info.filesize == 5 && !remote.sync(file);
    // The second of four negotiated blocks fails. Later replies still belong
    // to this batch, and the next operation must see a clean session.
    sftp_file rejected{};
    if (remote.open("/rejected", rejected, O_CREAT | O_EXCL | O_RDWR, 0600) ||
        remote.write(rejected, 0, data.data(), data.size()) != -EACCES ||
        remote.fstat(rejected, info) || info.filesize != data.size())
        throw std::runtime_error("failed write lost its status or left pending replies");
    remote.close(rejected);
    // Replace the original name. FSETSTAT and its missing-time lookup must follow the handle.
    sftp_file replacement{};
    if (!ok || remote.rename("/result", "/scratch/data", true) ||
        remote.open("/result", replacement, O_CREAT | O_EXCL | O_RDWR, 0600))
        throw std::runtime_error("cannot replace open file");
    remote.close(replacement);
    if (!remote.rename("/scratch/data", "/result", false))
        throw std::runtime_error("non-replacing rename replaced its target");
    attribute_update change{};
    change.size = 2;
    change.atime = change.mtime = 1700000000;
    if (remote.setattr("/result", nullptr, change) || remote.stat("/result", info) ||
        info.filesize != 2 || info.mtime != *change.mtime)
        throw std::runtime_error("combined path update failed");
    change.size = 4;
    change.mode = 0600;
    change.mtime = 1700000100;
    if (remote.setattr("/result", file, change) || remote.fstat(file, info) ||
        info.filesize != 4 || info.mtime != *change.mtime ||
        remote.stat("/result", info) || info.filesize != 2)
        throw std::runtime_error("combined update lost handle identity");
    change.mode.reset();
    change.mtime.reset();
    change.size.reset();
    if (remote.setattr("/result", file, change) || remote.fstat(file, info) ||
        info.mtime != 1700000100)
        throw std::runtime_error("access update changed modification time");
    change.size = 3;
    if (remote.setattr(nullptr, file, change) || remote.fstat(file, info) ||
        info.filesize != 3 || info.mtime == 1700000100)
        throw std::runtime_error("truncate did not preserve its new mtime");
    remote.close(file);
    change.size.reset();
    change.mtime = 1700000200;
    if (remote.setattr("/scratch", nullptr, change) || remote.stat("/scratch", info) ||
        info.mtime != *change.mtime || remote.truncate("/scratch/data", 3) ||
        remote.remove("/result", false) ||
        remote.rename("/scratch/data", "/result", false) || remote.remove("/scratch", true))
        throw std::runtime_error("write, truncate or directory cleanup failed");
}

int serve_mount(sftp_mount &remote, std::string fixture, mount_lifetime &lifetime) {
    if (lifetime.stream) {
        const auto *scenario = std::getenv("SSHO_MOUNT_SCENARIO");
        if (!scenario)
            throw std::runtime_error("Missing mount probe scenario");
        fixture = scenario;
    }
    if (lifetime.stream && fixture == "handle-time") {
        sftp_file file{};
        if (remote.open("/before", file, O_RDONLY) || remote.rename("/before", "/after", false))
            throw std::runtime_error("cannot move read handle");
        attribute_update change{};
        change.mtime = 1700000100;
        attrs info{};
        if (remote.setattr(nullptr, file, change, &info) || info.mtime != *change.mtime)
            throw std::runtime_error("cannot set time through moved read handle");
        remote.close(file);
        return 0;
    }
    if (lifetime.stream && fixture == "resolve") {
        auto dir = remote.resolve("./sub");
        auto file = remote.resolve("sub/./target");
        auto missing = remote.resolve("missing");
        auto denied = remote.resolve("../outside");
        if (!dir || dir->name != "/sub" || !dir->info.directory ||
            !file || file->name != "/sub/target" || file->info.directory || file->info.filesize != 3 ||
            missing || missing.error() != -ENOENT || denied || denied.error() != -EACCES)
            throw std::runtime_error("incorrect realpath-stat reply");
        return 0;
    }
    if (lifetime.stream && fixture == "resolve-link") {
        if (remote.resolve("alias"))
            throw std::runtime_error("realpath-stat followed a forbidden link");
        return 0;
    }
    if (lifetime.stream && fixture == "markers") {
        constexpr int size = 2 * 1024 * 1024;
        str data(size, 'a'), buffer(size + 1, 0);
        for (int i = 0; i < size; i += 4096)
            data[i] = char(i / 4096);
        sftp_file file{};
        if (remote.open("/bulk", file, O_CREAT | O_EXCL | O_RDWR, 0600) ||
            remote.write(file, 0, data.data(), size) != size ||
            remote.read(file, 0, buffer.data(), buffer.size()) != size ||
            !buffer.starts_with(data))
            throw std::runtime_error("incorrect full-window transfer");
        // The marker belongs to the last DATA reply, never to the handle.
        if (remote.write(file, size, "tail", 4) != 4 ||
            remote.read(file, size, buffer.data(), 4096) != 4 || !buffer.starts_with("tail") ||
            remote.read(file, size + 4, buffer.data(), 1) != 0 ||
            remote.read(file, 0, buffer.data(), 5) != 5 ||
            !buffer.starts_with(str_view(data).substr(0, 5)))
            throw std::runtime_error("append or seek after EOF failed");
        remote.close(file);
        auto listing = remote.list("/listing");
        if (!listing || (*listing)->size() != 640)
            throw std::runtime_error("incomplete directory");
        vec<str> names;
        for (const auto &item : **listing)
            names.push_back(item.name);
        std::ranges::sort(names);
        for (int i = 0; i < 640; ++i)
            if (names[i] != std::format("{:04}-{}", i, str(100, 'x')))
                throw std::runtime_error("incorrect directory page");
        return 0;
    }
    if (lifetime.stream && fixture == "remove") {
        if (!remote.remove("/sub", true) || !remote.remove("/sub/file", true))
            throw std::runtime_error("RMDIR accepted a nonempty directory or file");
        sftp_file file{};
        char data[4]{};
        if (remote.open("/sub/file", file) || remote.read(file, 0, data, 4) != 4 ||
            str_view(data, 4) != "keep")
            throw std::runtime_error("rejected removal changed file contents");
        remote.close(file);
        if (remote.remove("/sub/file", false) || !remote.remove("/sub", false) ||
            remote.remove("/sub", true))
            throw std::runtime_error("incorrect REMOVE or RMDIR behavior");
        return 0;
    }
    if (lifetime.stream) {
        sftp_file file{};
        attrs info{};
        if (remote.open("/../outside", file) != -EACCES)
            throw std::runtime_error("open-stat escaped export root");
        if (remote.open("/document", file) || remote.fstat(file, info) ||
            info.filesize != 6 || remote.metrics().stat_hits != 1)
            throw std::runtime_error("open-stat did not seed handle attributes");
        char data[6]{};
        if (remote.read(file, 0, data, sizeof data) != 6 || str_view(data, 6) != "abcdef")
            throw std::runtime_error("invalid open-stat handle");
        remote.close(file);
        return 0;
    }
    if (fixture == "reconnect-probe") {
        const bool first = !lifetime.ready;
        lifetime.announce(remote);
        attrs info{};
        if (first) {
            if (!remote.stat("/disconnect", info) || remote.connected())
                throw std::runtime_error("expected transport loss");
            lifetime.disconnected = true;
        } else if (remote.stat("/after", info) || info.filesize != 5)
            throw std::runtime_error("rebuilt session failed");
        return 0;
    }
    if (fixture == "write-probe" && remote.read_write()) {
        check_writes(remote);
        return 0;
    }
    if (remote.read_write() || remote.truncate("/document", 0) != -EROFS ||
        remote.remove("/document", false) != -EROFS)
        throw std::runtime_error("read-only mode accepted mutation");
    check_lru();
    attrs info{};
    if (!remote.list("/") || !remote.list("/") || remote.stat("/document", info) ||
        remote.stat("/missing", info) != -ENOENT || remote.stat("/missing", info) != -ENOENT)
        throw std::runtime_error("directory lookup failed");
    sftp_file file{};
    if (remote.open("/document", file) || remote.fstat(file, info) ||
        info.filesize != 10 * 65536 + 23)
        throw std::runtime_error("open-stat failed");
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
