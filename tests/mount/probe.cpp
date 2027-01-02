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
    mount_client::file file{};
    attrs info{};
    if (remote.mkdir(scratch.c_str(), 0700) ||
        remote.open(result.c_str(), file, O_CREAT | O_EXCL | O_RDWR, 0600))
        throw std::runtime_error("exclusive creation failed");
    // Span multiple blocks, then overwrite inside a previously read window.
    std::string data(3 * 256 * 1024 + 1, 'a');
    std::string window(4096, 0);
    bool ok = file.write(0, data.data(), data.size(), &info) == int(data.size()) &&
              info.filesize == data.size() && !file.stat(info) && info.filesize == data.size() &&
              file.read(1, window.data(), window.size()) == int(window.size()) &&
              file.write(1, "XY", 2) == 2 &&
              file.read(1, window.data(), 2) == 2 && window.starts_with("XY") &&
              !file.setattr({.size = 5}) &&
              !file.stat(info) && info.filesize == 5 && !file.sync();
    // The second of four negotiated blocks fails. Later replies still belong
    // to this batch, and the next operation must see a clean session.
    mount_client::file rejected{};
    if (remote.open((root + "/rejected").c_str(), rejected, O_CREAT | O_EXCL | O_RDWR, 0600) ||
        rejected.write(0, data.data(), data.size()) != -EACCES ||
        rejected.stat(info) || info.filesize != data.size())
        throw std::runtime_error("failed write lost its status or left pending replies");
    rejected.close();
    // Replace the original name. SETATTR and its returned snapshot must follow the handle.
    mount_client::file replacement{};
    if (!ok || remote.rename(result.c_str(), data_path.c_str(), true) ||
        remote.open(result.c_str(), replacement, O_CREAT | O_EXCL | O_RDWR, 0600))
        throw std::runtime_error("cannot replace open file");
    replacement.close();
    if (!remote.rename(data_path.c_str(), result.c_str(), false))
        throw std::runtime_error("non-replacing rename replaced its target");
    attribute_update change{};
    change.size = 2;
    change.atime = change.mtime = 1700000000;
    if (remote.setattr(result, change) || remote.stat(result.c_str(), info) ||
        info.filesize != 2 || info.mtime != *change.mtime)
        throw std::runtime_error("combined path update failed");
    change.size = 4;
    change.mode = 0600;
    change.mtime = 1700000100;
    if (file.setattr(change) || file.stat(info) ||
        info.filesize != 4 || info.mtime != *change.mtime ||
        remote.stat(result.c_str(), info) || info.filesize != 2)
        throw std::runtime_error("combined update lost handle identity");
    change.mode.reset();
    change.mtime.reset();
    change.size.reset();
    if (file.setattr(change) || file.stat(info) ||
        info.mtime != 1700000100)
        throw std::runtime_error("access update changed modification time");
    change.size = 3;
    if (file.setattr(change) || file.stat(info) ||
        info.filesize != 3 || info.mtime == 1700000100)
        throw std::runtime_error("truncate did not preserve its new mtime");
    file.close();
    change.size.reset();
    change.mtime = 1700000200;
    if (remote.setattr(scratch, change) || remote.stat(scratch.c_str(), info) ||
        info.mtime != *change.mtime || remote.setattr(data_path.c_str(), {.size = 3}) ||
        remote.remove(result.c_str(), false) ||
        remote.rename(data_path.c_str(), result.c_str(), false) || remote.remove(scratch.c_str(), true))
        throw std::runtime_error("write, truncate or directory cleanup failed");
}

static void create_file(mount_client &remote, const char *path, str_view data) {
    mount_client::file file{};
    if (remote.open(path, file, O_CREAT | O_EXCL | O_WRONLY, 0600) ||
        file.write(0, data.data(), data.size()) != int(data.size()))
        throw std::runtime_error(std::format("cannot create {}", path));
    file.close();
}

static void expect_data(mount_client::file &file, str_view expected) {
    str data(expected.size() + 1, 0);
    if (file.read(0, data.data(), data.size()) != int(expected.size()) ||
        !data.starts_with(expected))
        throw std::runtime_error("unexpected file contents");
    file.close();
}

static void check_volume(mount_client &remote) {
    auto root = remote.resolve(".");
    filesystem_space space{};
    if (!root || root->name != "/" || remote.space(space) || !space.f_blocks ||
        space.f_bavail > space.f_bfree)
        throw std::runtime_error("invalid export root or volume capacity");
    create_file(remote, "/document.txt", "old document");
    create_file(remote, "/replacement.txt", "replacement");
    mount_client::file old{}, current{};
    attrs before{}, after{};
    if (remote.open("/document.txt", old) ||
        remote.stat("/document.txt", before) ||
        remote.rename("/replacement.txt", "/document.txt", true) ||
        remote.stat("/document.txt", after) || before.id.path == after.id.path ||
        remote.open("/document.txt", current))
        throw std::runtime_error("cannot replace open document");
    auto original = std::move(old);
    if (old || old.close()) throw std::runtime_error("moved file still owns fid");
    expect_data(original, "old document");
    expect_data(current, "replacement");
}

static void check_directory(mount_client &remote) {
    if (remote.mkdir("/sub", 0700))
        throw std::runtime_error("cannot create subdirectory");
    mount_client::file dir, child, alias, other;
    attrs walked{};
    if (remote.walk("/sub", dir, &walked) || !walked.directory || walked.id != dir.id() ||
        remote.rename("/sub", "/moved", false) ||
        remote.mkdir("/sub", 0700) || remote.mkdir({dir, "nested"}, 0700) ||
        remote.open({dir, "child"}, child, O_CREAT | O_EXCL | O_RDWR, 0600) ||
        child.write(0, "old", 3) != 3 || remote.walk({dir, "child"}, alias) ||
        !child.same_object(alias) || remote.walk("/sub", other) || dir.same_object(other))
        throw std::runtime_error("relative operations lost directory or qid identity");
    auto pinned = dir.list();
    if (!pinned || (*pinned)->size() != 2 || other.check_empty() ||
        remote.rename({dir, "child"}, {other, "renamed"}, false) || remote.remove({dir, "nested"}, true) ||
        dir.check_empty() || alias.close() || child.close() ||
        remote.remove({other, "renamed"}, false) || dir.close() || other.close() ||
        remote.remove("/moved", true))
        throw std::runtime_error("directory fid followed a reused name");
    create_file(remote, "/数据", "abc");
    auto items = remote.list("/");
    if (!items || (*items)->size() != 2 ||
        !std::ranges::any_of(**items, [](const auto &e) { return e.name == "sub" && e.info.directory; }) ||
        !std::ranges::any_of(**items, [](const auto &e) { return e.name == "数据" && e.info.filesize == 3; }))
        throw std::runtime_error("missing directory attributes");
}

static void check_append(mount_client &remote) {
    auto append = [&](char value) {
        mount_client::file file{};
        if (remote.open("/log", file, O_CREAT | O_APPEND | O_WRONLY, 0600))
            throw std::runtime_error("cannot open append handle");
        const str record(128, value);
        for (int i = 0; i < 64; ++i)
            if (file.write(0, record.data(), record.size()) != 128)
                throw std::runtime_error("short append");
        file.close();
    };
    auto first = std::async(std::launch::async, append, 'A');
    append('B');
    first.get();
    mount_client::file file{};
    str data(2 * 64 * 128 + 1, 0);
    if (remote.open("/log", file) || file.read(0, data.data(), data.size()) != int(data.size() - 1))
        throw std::runtime_error("incorrect append length");
    file.close();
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
    mount_client::file file{};
    if (remote.open("../outside", file) != -EACCES)
        throw std::runtime_error("parent lookup escaped export");
}

static void check_outside_link(mount_client &remote) {
    mount_client::file file{};
    if (!remote.open("link/secret", file))
        throw std::runtime_error("opened file outside export");
}

static void check_replaced_handles(mount_client &remote) {
    constexpr auto path = "/数据.txt";
    mount_client::file writer{}, reader{};
    if (remote.open(path, writer, O_CREAT | O_EXCL | O_RDWR, 0600) ||
        writer.write(0, "abcdef", 6) != 6 || remote.open(path, reader) ||
        remote.rename(path, "/old", false))
        throw std::runtime_error("cannot move open file");
    create_file(remote, path, "replacement");
    if (writer.write(1, "XY", 2) != 2 || writer.setattr({.size = 3}) ||
        writer.sync())
        throw std::runtime_error("cannot update moved writer");
    attrs info{};
    char data[3]{};
    if (reader.stat(info) || info.filesize != 3 ||
        reader.read(0, data, 3) != 3 || str_view(data, 3) != "aXY")
        throw std::runtime_error("reader lost original file");
    writer.close();
    reader.close();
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
    if (remote.setattr("/sub/source", {.size = 3}) || remote.rename("/sub/source", "/sub/target", true))
        throw std::runtime_error("cannot replace target");
    check_resolve(remote);
}

static void check_create(mount_client &remote) {
    create_file(remote, "/file", "old");
    mount_client::file reader{}, writer{};
    if (remote.open("/file", reader) ||
        remote.open("/file", writer, O_WRONLY | O_CREAT | O_EXCL, 0600) != -EEXIST)
        throw std::runtime_error("exclusive create did not reject existing file");
    attrs info{};
    if (remote.open("/file", writer, O_WRONLY | O_CREAT | O_TRUNC, 0600) ||
        reader.stat(info) || info.filesize != 0)
        throw std::runtime_error("original handle did not see truncation");
    writer.close();
    reader.close();
}

static void check_handle_time(mount_client &remote) {
    mount_client::file file{};
    if (remote.open("/before", file, O_RDONLY) || remote.rename("/before", "/after", false))
        throw std::runtime_error("cannot move read handle");
    if (remote.rename("/replacement", "/before", false))
        throw std::runtime_error("cannot reuse original path");
    mount_client::file duplicate{};
    if (remote.open("/before", duplicate, O_CREAT | O_EXCL | O_WRONLY, 0600) != -EEXIST)
        throw std::runtime_error("exclusive create did not reject existing file");
    attribute_update change{};
    change.mtime = 1700000100;
    attrs info{};
    if (file.setattr(change, &info) || info.mtime != *change.mtime)
        throw std::runtime_error("cannot set time through moved read handle");
    char data[3]{};
    if (file.read(0, data, sizeof(data)) != 3 || str_view(data, 3) != "old" ||
        file.stat(info) || info.filesize != 3 || info.mtime != *change.mtime ||
        remote.stat("/before", info) || info.filesize != 5 ||
        remote.stat("/after", info) || info.filesize != 3 || info.mtime != *change.mtime)
        throw std::runtime_error("moved handle and replacement path lost their identities");
    file.close();
}

static void check_resolve_link(mount_client &remote) {
    if (remote.resolve("alias"))
        throw std::runtime_error("canonical lookup followed a forbidden link");
}

static void check_transfer(mount_client &remote) {
    constexpr int size = 4 * 1024 * 1024; // Two full reverse-pipe windows.
    str data(size, 'a'), buffer(size + 1, 0);
    for (int i = 0; i < size; i += 4096)
        data[i] = char(i / 4096);
    mount_client::file file{};
    attrs updated{};
    if (remote.open("/bulk", file, O_CREAT | O_EXCL | O_RDWR, 0600) ||
        file.write(0, data.data(), size, &updated) != size || updated.filesize != size ||
        file.read(0, buffer.data(), buffer.size()) != size ||
        !buffer.starts_with(data))
        throw std::runtime_error("incorrect full-window transfer");
    // The marker belongs to the last DATA reply, never to the handle.
    if (file.write(size, "tail", 4) != 4 ||
        file.read(size, buffer.data(), 4096) != 4 || !buffer.starts_with("tail") ||
        file.read(size + 4, buffer.data(), 1) != 0 ||
        file.read(0, buffer.data(), 5) != 5 ||
        !buffer.starts_with(str_view(data).substr(0, 5)))
        throw std::runtime_error("append or seek after EOF failed");
    mount_client::file reader{};
    if (remote.open("/bulk", reader)) throw std::runtime_error("open second handle");
    auto prime = [&] {
        if (reader.read(0, buffer.data(), 4096) != 4096 ||
            reader.read(4096, buffer.data(), 4096) != 4096)
            throw std::runtime_error("cannot prime writable read-ahead");
    };
    prime();
    if (file.write(8192, "XY", 2) != 2 ||
        reader.read(8192, buffer.data(), 2) != 2 || !buffer.starts_with("XY"))
        throw std::runtime_error("stale read-ahead after cross-handle write");
    prime();
    {
        std::fstream external("bulk", std::ios::binary | std::ios::in | std::ios::out);
        external.exceptions(std::ios::badbit | std::ios::failbit);
        external.seekp(8192).write("AB", 2);
        external.close();
    }
    std::this_thread::sleep_for(std::chrono::milliseconds(20));
    if (reader.read(8192, buffer.data(), 2) != 2 || !buffer.starts_with("AB"))
        throw std::runtime_error("expired read-ahead hid external write");
    prime();
    if (remote.setattr("/bulk", {.size = 8192}) || reader.read(8192, buffer.data(), 2) != 0)
        throw std::runtime_error("stale read-ahead after path truncate");
    if (file.write(8192, "XY", 2) != 2)
        throw std::runtime_error("cannot extend file after truncate");
    prime();
    mount_client::file truncator{};
    if (remote.open("/bulk", truncator, O_WRONLY | O_TRUNC) ||
        reader.read(8192, buffer.data(), 2) != 0)
        throw std::runtime_error("stale read after truncating open");
    truncator.close();
    reader.close();
    file.close();
    if (remote.mkdir("/listing", 0700))
        throw std::runtime_error("cannot create listing directory");
    vec<str> expected, actual;
    for (int i = 0; i < 640; ++i) {
        expected.push_back(std::format("{:04}-{}", i, str(100, 'x')));
        if (remote.open("/listing/" + expected.back(), file, O_CREAT | O_EXCL | O_WRONLY, 0600))
            throw std::runtime_error("cannot create listing entry");
        file.close();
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
    mount_client::file file{};
    char data[4]{};
    if (remote.open("/sub/file", file) || file.read(0, data, 4) != 4 ||
        str_view(data, 4) != "keep")
        throw std::runtime_error("rejected removal changed file contents");
    file.close();
    if (remote.remove("/sub/file", false) || !remote.remove("/sub", false) ||
        remote.remove("/sub", true))
        throw std::runtime_error("incorrect REMOVE or RMDIR behavior");
}

static void check_open_stat(mount_client &remote, const str &document) {
    mount_client::file file{};
    attrs info{};
    if (remote.open("/../outside", file) != -EACCES)
        throw std::runtime_error("open-stat escaped export root");
    if (remote.open(document.c_str(), file) || file.stat(info) ||
        info.filesize != 6)
        throw std::runtime_error("open-stat did not seed handle attributes");
    char data[6]{};
    if (file.read(0, data, sizeof data) != 6 || str_view(data, 6) != "abcdef")
        throw std::runtime_error("invalid open-stat handle");
    file.close();
    if (remote.open(document.c_str(), file) || file.read(2, data, 3) != 3 ||
        str_view(data, 3) != "cde")
        throw std::runtime_error("invalid inline read on reopen");
    file.close();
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
            mount_client::file file{};
            if (remote.open(path + "visible", file)) throw std::runtime_error("missing nested file");
            expect_data(file, "ok");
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
    if (fixture == "parallel-open") {
        attrs info{};
        // Establish WATCH first. Renewals remain ordered with their dependent operation.
        if (remote.stat(document, info)) throw std::runtime_error("cannot warm parent watch");
        mount_client::file a, b;
        auto first = std::async(std::launch::async, [&] { return remote.open(document, a); });
        int second = remote.open(root + "/other", b);
        if (first.get() || second) throw std::runtime_error("parallel OPENAT failed");
        char data[5];
        if (a.read(0, data, 5) != 5 || str_view(data, 5) != "aaaaa")
            throw std::runtime_error("misdirected OPENAT");
        expect_data(b, "other");
        return a.close();
    }
    if (fixture == "parallel-probe") {
        mount_client::file file{};
        // Both reads must cross the wire for the peer to reverse their reply order.
        if (remote.open(document, file, O_RDONLY, 0, nullptr, {}))
            throw std::runtime_error("parallel open failed");
        auto read = [&](u64 offset, char expected) {
            str buffer(4096, 0);
            return file.read(offset, buffer.data(), buffer.size()) == 4096 &&
                   buffer == str(4096, expected);
        };
        auto first = std::async(std::launch::async, read, 0, 'a');
        auto second = std::async(std::launch::async, read, 8192, 'b');
        if (!first.get() || !second.get()) throw std::runtime_error("misdirected read reply");
        file.close();
        return 0;
    }
    if (fixture == "inline-probe" && !remote.read_write()) {
        check_open_stat(remote, document);
        using clock = std::chrono::steady_clock;
        arr<i64, 1000> samples{};
        for (auto &ns : samples) {
            const auto start = clock::now();
            mount_client::file file{};
            char data[6];
            if (remote.open(document.c_str(), file) || file.read(0, data, 6) != 6 ||
                str_view(data, 6) != "abcdef")
                throw std::runtime_error("incorrect inline data");
            file.close();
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
                mount_client::file file{};
                str data(512 * 1024, 'x');
                if (remote.open((root + "/partial").c_str(), file, O_CREAT | O_WRONLY | O_APPEND, 0600) ||
                    file.write(0, data.data(), data.size()) >= 0)
                    throw std::runtime_error("expected interrupted append");
                file.close();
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
    if (remote.read_write() || remote.setattr(document.c_str(), {.size = 0}) != -EROFS ||
        remote.remove(document.c_str(), false) != -EROFS)
        throw std::runtime_error("read-only mode accepted mutation");
    attrs info{};
    if (!remote.list(root) || !remote.list(root) || remote.stat(document.c_str(), info) ||
        remote.stat(root + "/missing", info) != -ENOENT || remote.stat(root + "/missing", info) != -ENOENT)
        throw std::runtime_error("directory lookup failed");
    mount_client::file file{};
    if (remote.open(document.c_str(), file) || file.stat(info) ||
        info.filesize != 10 * 65536 + 23)
        throw std::runtime_error("open-stat failed");
    constexpr size_t block = 64 * 1024;
    std::vector<char> data(12 * block);
    const auto count = file.read(0, data.data(), data.size());
    if (count != 10 * block + 23)
        throw std::runtime_error("incorrect EOF: " + std::to_string(count));
    for (int i = 0; i < count; ++i)
        if (data[i] != static_cast<char>(i / block))
            throw std::runtime_error("out-of-order data");
    if (file.read(block - 1, data.data(), 2) != 2 || data[0] != 0 || data[1] != 1)
        throw std::runtime_error("seek after EOF failed");
    if (file.read(block, data.data(), block) != block ||
        file.read(block + 3, data.data(), 2) != 2 || data[0] != 1 || data[1] != 1)
        throw std::runtime_error("cached subrange failed");
    constexpr auto end = 10 * block;
    if (file.read(end - 8192, data.data(), 4096) != 4096 ||
        file.read(end - 4096, data.data(), 4096) != 4096 ||
        file.read(end, data.data(), 4096) != 23 || data[22] != 10 ||
        file.read(end + 23, data.data(), 4096) != 0)
        throw std::runtime_error("incorrect sequential read across EOF");
    file.close();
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
