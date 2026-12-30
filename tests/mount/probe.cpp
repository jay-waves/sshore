#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#ifdef _WIN32
#include <windows.h>
#endif
#include "mount_client.hpp"
#include <algorithm>
#include <cstdlib>
#include <chrono>
#include <format>
#include <fstream>
#include <iostream>
#include <future>
#include <fcntl.h>
#include <cerrno>
#include <stdexcept>
#include <thread>

namespace ssho {
void probe_watch(mount_client &, str_view);

// Exercise the same worker, authentication and request engine without a kernel mount.
static void check_writes(mount_client &remote, const str &root) {
    const auto scratch = root + "/scratch", result = root + "/result", data_path = scratch + "/data";
    file_id file{};
    attrs info{};
    if (remote.mkdir(scratch.c_str(), 0700) ||
        remote.open(result.c_str(), file, O_CREAT | O_EXCL | O_RDWR, 0600))
        throw std::runtime_error("exclusive creation failed");
    // Span multiple blocks, then overwrite inside a previously read window.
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
    file_id rejected{};
    if (remote.open((root + "/rejected").c_str(), rejected, O_CREAT | O_EXCL | O_RDWR, 0600) ||
        remote.write(rejected, 0, data.data(), data.size()) != -EACCES ||
        remote.fstat(rejected, info) || info.filesize != data.size())
        throw std::runtime_error("failed write lost its status or left pending replies");
    remote.close(rejected);
    // Replace the original name. SETATTR and its returned snapshot must follow the handle.
    file_id replacement{};
    if (!ok || remote.rename(result.c_str(), data_path.c_str(), true) ||
        remote.open(result.c_str(), replacement, O_CREAT | O_EXCL | O_RDWR, 0600))
        throw std::runtime_error("cannot replace open file");
    remote.close(replacement);
    if (!remote.rename(data_path.c_str(), result.c_str(), false))
        throw std::runtime_error("non-replacing rename replaced its target");
    attribute_update change{};
    change.size = 2;
    change.atime = change.mtime = 1700000000;
    if (remote.setattr(result.c_str(), 0, change) || remote.stat(result.c_str(), info) ||
        info.filesize != 2 || info.mtime != *change.mtime)
        throw std::runtime_error("combined path update failed");
    change.size = 4;
    change.mode = 0600;
    change.mtime = 1700000100;
    if (remote.setattr(result.c_str(), file, change) || remote.fstat(file, info) ||
        info.filesize != 4 || info.mtime != *change.mtime ||
        remote.stat(result.c_str(), info) || info.filesize != 2)
        throw std::runtime_error("combined update lost handle identity");
    change.mode.reset();
    change.mtime.reset();
    change.size.reset();
    if (remote.setattr(result.c_str(), file, change) || remote.fstat(file, info) ||
        info.mtime != 1700000100)
        throw std::runtime_error("access update changed modification time");
    change.size = 3;
    if (remote.setattr(nullptr, file, change) || remote.fstat(file, info) ||
        info.filesize != 3 || info.mtime == 1700000100)
        throw std::runtime_error("truncate did not preserve its new mtime");
    remote.close(file);
    change.size.reset();
    change.mtime = 1700000200;
    if (remote.setattr(scratch.c_str(), 0, change) || remote.stat(scratch.c_str(), info) ||
        info.mtime != *change.mtime || remote.truncate(data_path.c_str(), 3) ||
        remote.remove(result.c_str(), false) ||
        remote.rename(data_path.c_str(), result.c_str(), false) || remote.remove(scratch.c_str(), true))
        throw std::runtime_error("write, truncate or directory cleanup failed");
}

static void create_file(mount_client &remote, const char *path, str_view data) {
    file_id file{};
    if (remote.open(path, file, O_CREAT | O_EXCL | O_WRONLY, 0600) ||
        remote.write(file, 0, data.data(), data.size()) != int(data.size()))
        throw std::runtime_error(std::format("cannot create {}", path));
    remote.close(file);
}

static void expect_data(mount_client &remote, file_id file, str_view expected) {
    str data(expected.size() + 1, 0);
    if (remote.read(file, 0, data.data(), data.size()) != int(expected.size()) ||
        !data.starts_with(expected))
        throw std::runtime_error("unexpected file contents");
    remote.close(file);
}

static void check_volume(mount_client &remote) {
    auto root = remote.resolve(".");
    filesystem_space space{};
    if (!root || root->name != "/" || remote.space(space) || !space.f_blocks ||
        space.f_bavail > space.f_bfree)
        throw std::runtime_error("invalid export root or volume capacity");
    create_file(remote, "/document.txt", "old document");
    create_file(remote, "/replacement.txt", "replacement");
    file_id old{}, current{};
    if (remote.open("/document.txt", old) ||
        remote.rename("/replacement.txt", "/document.txt", true) ||
        remote.open("/document.txt", current))
        throw std::runtime_error("cannot replace open document");
    expect_data(remote, old, "old document");
    expect_data(remote, current, "replacement");
}

static void check_directory(mount_client &remote) {
    if (remote.mkdir("/sub", 0700))
        throw std::runtime_error("cannot create subdirectory");
    create_file(remote, "/数据", "abc");
    auto items = remote.list("/");
    if (!items || (*items)->size() != 2 ||
        !std::ranges::any_of(**items, [](const auto &e) { return e.name == "sub" && e.info.directory; }) ||
        !std::ranges::any_of(**items, [](const auto &e) { return e.name == "数据" && e.info.filesize == 3; }))
        throw std::runtime_error("missing directory attributes");
}

static void check_append(mount_client &remote) {
    auto append = [&](char value) {
        file_id file{};
        if (remote.open("/log", file, O_CREAT | O_APPEND | O_WRONLY, 0600))
            throw std::runtime_error("cannot open append handle");
        const str record(128, value);
        for (int i = 0; i < 64; ++i)
            if (remote.write(file, 0, record.data(), record.size()) != 128)
                throw std::runtime_error("short append");
        remote.close(file);
    };
    auto first = std::async(std::launch::async, append, 'A');
    append('B');
    first.get();
    file_id file{};
    str data(2 * 64 * 128 + 1, 0);
    if (remote.open("/log", file) || remote.read(file, 0, data.data(), data.size()) != int(data.size() - 1))
        throw std::runtime_error("incorrect append length");
    remote.close(file);
    const str a(128, 'A'), b(128, 'B');
    int count = 0;
    for (usize i = 0; i + 128 <= data.size(); i += 128) {
        auto record = str_view(data).substr(i, 128);
        if (record == a)
            ++count;
        else if (record != b)
            throw std::runtime_error("torn append");
    }
    if (count != 64)
        throw std::runtime_error("missing append records");
}

static void check_parent(mount_client &remote) {
    file_id file{};
    if (remote.open("../outside", file) != -EACCES)
        throw std::runtime_error("parent lookup escaped export");
}

static void check_outside_link(mount_client &remote) {
    file_id file{};
    if (!remote.open("link/secret", file))
        throw std::runtime_error("opened file outside export");
}

static void check_replaced_handles(mount_client &remote) {
    constexpr auto path = "/数据.txt";
    file_id writer{}, reader{};
    if (remote.open(path, writer, O_CREAT | O_EXCL | O_RDWR, 0600) ||
        remote.write(writer, 0, "abcdef", 6) != 6 || remote.open(path, reader) ||
        remote.rename(path, "/old", false))
        throw std::runtime_error("cannot move open file");
    create_file(remote, path, "replacement");
    if (remote.write(writer, 1, "XY", 2) != 2 || remote.truncate(nullptr, 3, writer) ||
        remote.sync(writer))
        throw std::runtime_error("cannot update moved writer");
    attrs info{};
    char data[3]{};
    if (remote.fstat(reader, info) || info.filesize != 3 ||
        remote.read(reader, 0, data, 3) != 3 || str_view(data, 3) != "aXY")
        throw std::runtime_error("reader lost original file");
    remote.close(writer);
    remote.close(reader);
}

static void check_resolve(mount_client &remote) {
    auto dir = remote.resolve("./sub");
    auto file = remote.resolve("./sub/./target");
    auto missing = remote.resolve("missing");
    auto denied = remote.resolve("../outside");
    if (!dir || dir->name != "/sub" || !dir->info.directory ||
        !file || file->name != "/sub/target" || file->info.directory || file->info.filesize != 3 ||
        missing || missing.error() != -ENOENT || denied || denied.error() != -EACCES)
        throw std::runtime_error("incorrect canonical lookup reply");
}

static void check_paths(mount_client &remote) {
    check_parent(remote);
    attrs info{};
    if (remote.stat("/", info) || !info.directory || remote.mkdir("/sub", 0700))
        throw std::runtime_error("invalid export root");
    create_file(remote, "/sub/source", "source");
    create_file(remote, "/sub/target", "target");
    if (remote.truncate("/sub/source", 3) || remote.rename("/sub/source", "/sub/target", true))
        throw std::runtime_error("cannot replace target");
    check_resolve(remote);
}

static void check_create(mount_client &remote) {
    create_file(remote, "/file", "old");
    file_id reader{}, writer{};
    if (remote.open("/file", reader) ||
        remote.open("/file", writer, O_WRONLY | O_CREAT | O_EXCL, 0600) != -EEXIST)
        throw std::runtime_error("exclusive create did not reject existing file");
    attrs info{};
    if (remote.open("/file", writer, O_WRONLY | O_CREAT | O_TRUNC, 0600) ||
        remote.fstat(reader, info) || info.filesize != 0)
        throw std::runtime_error("original handle did not see truncation");
    remote.close(writer);
    remote.close(reader);
}

static void check_handle_time(mount_client &remote) {
    file_id file{};
    if (remote.open("/before", file, O_RDONLY) || remote.rename("/before", "/after", false))
        throw std::runtime_error("cannot move read handle");
    if (remote.rename("/replacement", "/before", false))
        throw std::runtime_error("cannot reuse original path");
    file_id duplicate{};
    if (remote.open("/before", duplicate, O_CREAT | O_EXCL | O_WRONLY, 0600) != -EEXIST)
        throw std::runtime_error("exclusive create did not reject existing file");
    attribute_update change{};
    change.mtime = 1700000100;
    attrs info{};
    if (remote.setattr(nullptr, file, change, &info) || info.mtime != *change.mtime)
        throw std::runtime_error("cannot set time through moved read handle");
    char data[3]{};
    if (remote.read(file, 0, data, sizeof(data)) != 3 || str_view(data, 3) != "old" ||
        remote.fstat(file, info) || info.filesize != 3 || info.mtime != *change.mtime ||
        remote.stat("/before", info) || info.filesize != 5 ||
        remote.stat("/after", info) || info.filesize != 3 || info.mtime != *change.mtime)
        throw std::runtime_error("moved handle and replacement path lost their identities");
    remote.close(file);
}

static void check_resolve_link(mount_client &remote) {
    if (remote.resolve("alias"))
        throw std::runtime_error("canonical lookup followed a forbidden link");
}

static void check_transfer(mount_client &remote) {
    constexpr int size = 2 * 1024 * 1024;
    str data(size, 'a'), buffer(size + 1, 0);
    for (int i = 0; i < size; i += 4096)
        data[i] = char(i / 4096);
    file_id file{};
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
    file_id reader{};
    if (remote.open("/bulk", reader)) throw std::runtime_error("open second handle");
    auto prime = [&] {
        if (remote.read(reader, 0, buffer.data(), 4096) != 4096 ||
            remote.read(reader, 4096, buffer.data(), 4096) != 4096)
            throw std::runtime_error("cannot prime writable read-ahead");
    };
    prime();
    if (remote.write(file, 8192, "XY", 2) != 2 ||
        remote.read(reader, 8192, buffer.data(), 2) != 2 || !buffer.starts_with("XY"))
        throw std::runtime_error("stale read-ahead after cross-handle write");
    prime();
    {
        std::fstream external("bulk", std::ios::binary | std::ios::in | std::ios::out);
        external.exceptions(std::ios::badbit | std::ios::failbit);
        external.seekp(8192).write("AB", 2);
        external.close();
    }
    std::this_thread::sleep_for(std::chrono::milliseconds(20));
    if (remote.read(reader, 8192, buffer.data(), 2) != 2 || !buffer.starts_with("AB"))
        throw std::runtime_error("expired read-ahead hid external write");
    prime();
    if (remote.truncate("/bulk", 8192) || remote.read(reader, 8192, buffer.data(), 2) != 0)
        throw std::runtime_error("stale read-ahead after path truncate");
    if (remote.write(file, 8192, "XY", 2) != 2)
        throw std::runtime_error("cannot extend file after truncate");
    prime();
    file_id truncator{};
    if (remote.open("/bulk", truncator, O_WRONLY | O_TRUNC) ||
        remote.read(reader, 8192, buffer.data(), 2) != 0)
        throw std::runtime_error("stale read after truncating open");
    remote.close(truncator);
    remote.close(reader);
    remote.close(file);
    if (remote.mkdir("/listing", 0700))
        throw std::runtime_error("cannot create listing directory");
    vec<str> expected, actual;
    for (int i = 0; i < 640; ++i) {
        expected.push_back(std::format("{:04}-{}", i, str(100, 'x')));
        if (remote.open("/listing/" + expected.back(), file, O_CREAT | O_EXCL | O_WRONLY, 0600))
            throw std::runtime_error("cannot create listing entry");
        remote.close(file);
    }
    auto listing = remote.list("/listing");
    if (!listing) throw std::runtime_error("missing directory listing");
    for (const auto &item : **listing)
        actual.push_back(item.name);
    std::ranges::sort(actual);
    if (actual != expected) throw std::runtime_error("incorrect directory page");
}

static void check_remove(mount_client &remote) {
    if (remote.mkdir("/sub", 0700)) throw std::runtime_error("cannot create directory");
    create_file(remote, "/sub/file", "keep");
    if (!remote.remove("/sub", true) || !remote.remove("/sub/file", true))
        throw std::runtime_error("RMDIR accepted a nonempty directory or file");
    file_id file{};
    char data[4]{};
    if (remote.open("/sub/file", file) || remote.read(file, 0, data, 4) != 4 ||
        str_view(data, 4) != "keep")
        throw std::runtime_error("rejected removal changed file contents");
    remote.close(file);
    if (remote.remove("/sub/file", false) || !remote.remove("/sub", false) ||
        remote.remove("/sub", true))
        throw std::runtime_error("incorrect REMOVE or RMDIR behavior");
}

static void check_open_stat(mount_client &remote, const str &document) {
    file_id file{};
    attrs info{};
    if (remote.open("/../outside", file) != -EACCES)
        throw std::runtime_error("open-stat escaped export root");
    if (remote.open(document.c_str(), file) || remote.fstat(file, info) ||
        info.filesize != 6)
        throw std::runtime_error("open-stat did not seed handle attributes");
    char data[6]{};
    if (remote.read(file, 0, data, sizeof data) != 6 || str_view(data, 6) != "abcdef")
        throw std::runtime_error("invalid open-stat handle");
    remote.close(file);
    if (remote.open(document.c_str(), file) || remote.read(file, 2, data, 3) != 3 ||
        str_view(data, 3) != "cde")
        throw std::runtime_error("invalid inline read on reopen");
    remote.close(file);
}

void check_stream(mount_client &remote, str_view fixture) {
    static constexpr struct {
        str_view name;
        void (*run)(mount_client &);
    } checks[] = {
        {"boundaries", [](mount_client &remote) {
            auto list = remote.list("/");
            if (!list || (*list)->size() != 1 || (*list)->front().name != "segment")
                throw std::runtime_error("incorrect filtered listing");
            str path;
            for (int i = 0; i < 36; ++i) path += "segment/";
            file_id file{};
            if (remote.open(path + "visible", file)) throw std::runtime_error("missing nested file");
            expect_data(remote, file, "ok");
            vec<str> names{".ssho", "N", ".SSHO", "n", ".ssho.", "redirect"};
#ifdef _WIN32
            char alias[MAX_PATH];
            auto n = GetShortPathNameA(".ssho", alias, MAX_PATH);
            if (n && n < MAX_PATH) names.emplace_back(alias);
#endif
            for (auto &name : names)
                if (remote.resolve(name + "/private"))
                    throw std::runtime_error("visible management alias: " + name);
        }},
        {"handles", [](mount_client &remote) {
            check_create(remote);
            check_replaced_handles(remote);
            check_handle_time(remote);
            check_volume(remote);
            check_append(remote);
        }},
        {"paths", check_paths},
        {"directory", check_directory},
        {"outside-link", check_outside_link},
        {"resolve-link", check_resolve_link},
        {"transfer", check_transfer},
        {"remove", check_remove},
    };
    for (auto check : checks) {
        if (fixture == check.name) {
            check.run(remote);
            return;
        }
    }
    if (fixture == "watch" || fixture == "watch-reset") {
        probe_watch(remote, fixture);
        return;
    }
    throw std::runtime_error("Unknown stream probe scenario");
}

static str_view fixture;

int serve_mount(mount_client &remote, mount_lifetime &lifetime) {
    auto root = remote.remote_root();
    if (remote.uses_windows_paths() && root.size() >= 3 && root[2] == ':') {
        root[1] = char(root[1] | 32);
        root.erase(2, 1);
    }
    const auto document = root + "/document";
    if (fixture == "parallel-probe") {
        file_id file{};
        if (remote.open(document.c_str(), file)) throw std::runtime_error("parallel open failed");
        auto read = [&](u64 offset, char expected) {
            str buffer(4096, 0);
            return remote.read(file, offset, buffer.data(), buffer.size()) == 4096 &&
                   buffer == str(4096, expected);
        };
        auto first = std::async(std::launch::async, read, 0, 'a');
        auto second = std::async(std::launch::async, read, 8192, 'b');
        if (!first.get() || !second.get()) throw std::runtime_error("misdirected read reply");
        remote.close(file);
        return 0;
    }
    if (fixture == "inline-probe" && !remote.read_write()) {
        check_open_stat(remote, document);
        using clock = std::chrono::steady_clock;
        arr<i64, 1000> samples{};
        for (auto &ns : samples) {
            const auto start = clock::now();
            file_id file{};
            char data[6];
            if (remote.open(document.c_str(), file) || remote.read(file, 0, data, 6) != 6 ||
                str_view(data, 6) != "abcdef")
                throw std::runtime_error("incorrect inline data");
            remote.close(file);
            ns = std::chrono::duration_cast<std::chrono::nanoseconds>(clock::now() - start).count();
        }
        std::ranges::sort(samples);
        std::cout << std::format("inline n={} p50={} ns p99={} ns\n",
                                 samples.size(), samples[499], samples[989]);
        return 0;
    }
    if (fixture == "reconnect-probe") {
        const bool first = !lifetime.ready;
        lifetime.announce(remote);
        attrs info{};
        if (first) {
            if (remote.read_write()) {
                file_id file{};
                str data(512 * 1024, 'x');
                if (remote.open((root + "/partial").c_str(), file, O_CREAT | O_WRONLY | O_APPEND, 0600) ||
                    remote.write(file, 0, data.data(), data.size()) >= 0)
                    throw std::runtime_error("expected interrupted append");
                remote.close(file);
            } else if (!remote.stat(root + "/disconnect", info))
                throw std::runtime_error("unexpected disconnect lookup");
            if (remote.connected())
                throw std::runtime_error("expected transport loss");
            lifetime.disconnected = true;
        } else if (remote.stat(root + "/after", info) || info.filesize != 5)
            throw std::runtime_error("rebuilt session failed");
        return 0;
    }
    if (fixture == "write-probe" && remote.read_write()) {
        check_writes(remote, root);
        return 0;
    }
    if (fixture != "read-probe")
        throw std::runtime_error("Unknown mount probe scenario");
    if (remote.read_write() || remote.truncate(document.c_str(), 0) != -EROFS ||
        remote.remove(document.c_str(), false) != -EROFS)
        throw std::runtime_error("read-only mode accepted mutation");
    attrs info{};
    if (!remote.list(root) || !remote.list(root) || remote.stat(document.c_str(), info) ||
        remote.stat(root + "/missing", info) != -ENOENT || remote.stat(root + "/missing", info) != -ENOENT)
        throw std::runtime_error("directory lookup failed");
    file_id file{};
    if (remote.open(document.c_str(), file) || remote.fstat(file, info) ||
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
    constexpr auto end = 10 * block;
    if (remote.read(file, end - 8192, data.data(), 4096) != 4096 ||
        remote.read(file, end - 4096, data.data(), 4096) != 4096 ||
        remote.read(file, end, data.data(), 4096) != 23 || data[22] != 10 ||
        remote.read(file, end + 23, data.data(), 4096) != 0)
        throw std::runtime_error("incorrect sequential read across EOF");
    remote.close(file);
    return 0;
}
} // namespace ssho

namespace ssho { int local_probe(const char *, str_view); }

int main(int argc, char **argv) try {
    if (argc == 4 && std::string_view(argv[1]) == "--local")
        return ssho::local_probe(argv[2], argv[3]);
    if (argc > 2 && std::string_view(argv[argc - 2]) == "--fixture") {
        ssho::fixture = argv[argc - 1];
        argc -= 2;
        argv[argc] = nullptr;
    }
    return ssho::mount_main(argc, argv);
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
