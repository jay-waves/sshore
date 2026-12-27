#include "mount_io.hpp"
#include "fs_rpc_client.hpp"
#include "stdio_stream.hpp"
#include "mount_process.hpp"
#include "mount_protocol.hpp"
#include "watch_fixture.hpp"
#include "ssh_client.hpp"
#include <algorithm>
#include <atomic>
#include <charconv>
#include <chrono>
#include <cstring>
#include <filesystem>
#include <fstream>
#include <iostream>
#include <random>
#include <stdexcept>
#include <thread>

namespace ssho {
namespace fs = std::filesystem;


namespace {
using namespace std::chrono_literals;
using timer = std::chrono::steady_clock;

using operation_type = void (*)(sftp_mount &, usize);

operation_type select_operation(str_view name) {
    if (name == "watch-change")
        return [](sftp_mount &remote, usize i) { change_and_wait(remote, i + 1); };
    if (name == "watch-ack")
        return [](sftp_mount &remote, usize i) {
            // Rotate past the subscription limit to force a new watch each time.
            auto path = "/" + std::to_string(i % (watch_limit + 1)) + "/absent";
            attrs info{};
            if (remote.stat(path, info) != -ENOENT)
                throw std::runtime_error("unexpected watch target");
        };
    if (name == "stat")
        return [](sftp_mount &remote, usize) {
            attrs info{};
            if (remote.stat("/item", info) || info.filesize != 14)
                throw std::runtime_error("incorrect file size");
        };
    if (name == "readdir")
        return [](sftp_mount &remote, usize) {
            auto entries = remote.list("/");
            if (!entries || (*entries)->size() != 2)
                throw std::runtime_error("incorrect listing");
        };
    if (name == "open-small-read")
        return [](sftp_mount &remote, usize) {
            sftp_file small{};
            char data[14]{};
            if (remote.open("/item", small) || remote.read(small, 0, data, sizeof(data)) != 14 ||
                str_view(data, 14) != "short document")
                throw std::runtime_error("invalid small read");
            remote.close(small);
        };
    throw std::invalid_argument("unknown mount benchmark");
}

void measure_load(str_view scenario, usize count, auto read, auto operation) {
    std::atomic<usize> bytes{};
    std::atomic_bool failed{};
    std::jthread download([&](std::stop_token stop) {
        while (!stop.stop_requested()) {
            if (!read()) {
                failed = true;
                return;
            }
            bytes += 2 << 20;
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
        operation(i);
        samples.push_back(std::chrono::duration_cast<std::chrono::nanoseconds>(timer::now() - before).count());
    }
    const auto elapsed = timer::now() - start;
    const auto transferred = bytes.load() - initial;
    download.request_stop();
    download.join();
    if (failed) throw std::runtime_error("bulk download failed");
    std::ranges::sort(samples);
    const auto seconds = std::chrono::duration<double>(elapsed).count();
    std::cerr << scenario << "  n=" << count << "  ns/op=" << seconds * 1e9 / count
              << "  bulk-MiB/s=" << transferred / seconds / (1 << 20);
    for (auto p : {50, 95, 99})
        std::cerr << "  p" << p << "-ms=" << samples[(p * count - 1) / 100] / 1e6;
    std::cerr << '\n';
}

void measure(sftp_mount &remote, str_view scenario, usize count) {
    const auto operation = select_operation(scenario);
    if (scenario == "watch-ack") {
        for (usize i = 0; i < std::min(count, watch_limit + 1); ++i)
            fs::create_directory(std::to_string(i));
    }
    attrs info{};
    if (scenario.contains("watch") &&
        (remote.stat("/item", info) || info.filesize || !remote.metrics().watch_acks))
        throw std::runtime_error("missing directory subscription");
    sftp_file file{};
    if (remote.open("/bulk", file))
        throw std::runtime_error("cannot open bulk file after watch");
    str buffer(2 << 20, 0);
    auto read = [&] { return remote.read(file, 0, buffer.data(), buffer.size()) == int(buffer.size()); };
    measure_load(scenario, count, read, [&](usize i) { operation(remote, i); });
    remote.close(file);
    const auto &stats = remote.metrics();
    if (stats.watch_errors ||
        (scenario == "watch-ack" && stats.watch_acks < count + 1) ||
        (scenario == "watch-change" && stats.changes < count))
        throw std::runtime_error("incomplete mount benchmark");
}

// One session per process. Both transports charge the same bytes to the download.
void pace(usize n) {
    static usize pending{};
    static auto due = timer::now();
    pending += n;
    if (pending >= 65536) {
        // Charge the entire batch at once. Carry timer overshoot into the next deadline.
        const auto now = timer::now();
        due = std::max(due, now - 16ms) + 2ms * static_cast<i64>(pending / 65536);
        pending %= 65536;
        std::this_thread::sleep_until(due);
    }
}

int paced_read(void *data, u32 size) {
    const int n = read_mount_stream(data, size);
    if (n > 0) pace(n);
    return n;
}

struct paced_pipe {
    stdio_stream pipe;
    task<results<usize>> read_some(const auto &buffers) {
        auto [ec, n] = co_await pipe.read_some(buffers);
        if (n) pace(n);
        co_return {ec, n};
    }
    auto write_some(const auto &buffers) { return pipe.write_some(buffers); }
    void cancel() { pipe.cancel(); }
};

// Match the uncached, writable SFTP scenarios. The queue owner drives Capy.
void measure_rpc(str_view scenario, usize count) {
    csio::io_context context{1};
    paced_pipe stream;
    const bool watching = scenario.starts_with("rpc-watch");
    std::atomic<usize> changes{};
    std::function<void(str_view)> notify;
    if (watching) notify = [&](str_view dir) {
        if (dir == "/") ++changes;
    };
    rpc::client peer(stream, std::move(notify));
    session_queue queue;
    auto check = [](bool ok) {
        if (!ok) throw std::runtime_error("invalid RPC benchmark response");
    };
    auto exchange = [&](rpc::request req, auto consume) {
        check(run(context, peer.exchange({&req, 1}, [&](u32, rpc::response r) {
            consume(r);
            r.finish();
        })) == 0);
    };
    auto call = [&](rpc::request req, auto consume) {
        auto guard = queue.acquire();
        exchange(std::move(req), consume);
    };
    call(rpc::hello({}, watching), [&](auto &r) {
        check(r.kind == rpc::result::ready && r.string().starts_with(watching ? "r" : "w") &&
              r.number() == u32(watching));
    });
    auto subscribe = [&](str_view path, str_view evict) {
        rpc::request req(rpc::op::watch);
        req.string(path).string(evict);
        call(std::move(req), [&](auto &r) {
            check(r.kind == rpc::result::status && !r.number() && r.string().empty() && r.string().empty());
        });
    };
    if (scenario == "rpc-watch-ack")
        for (usize i = 0; i < std::min(count, watch_limit + 1); ++i)
            fs::create_directory(std::to_string(i));
    if (watching) subscribe("/", "");
    auto open = [&](str_view name, usize size) {
        str handle;
        call(rpc::open_file(name, rpc::read), [&](auto &r) {
            check(r.kind == rpc::result::snapshot);
            handle = r.string();
            check(!handle.empty() && r.attributes().size == size);
        });
        return handle;
    };
    auto close = [&](str_view handle) {
        rpc::request req(rpc::op::close);
        req.string(handle);
        call(std::move(req), [&](auto &r) {
            check(r.kind == rpc::result::status && !r.number() && r.string().empty() && r.string().empty());
        });
    };
    str buffer(2 << 20, 0);
    auto file = open("/bulk", buffer.size());
    auto download = [&] {
        auto guard = queue.acquire(true);
        for (usize offset = 0; offset < buffer.size();) {
            vec<rpc::request> batch;
            batch.reserve(buffer.size() / transfer_block);
            for (auto pos = offset; pos < buffer.size(); pos += transfer_block) {
                batch.push_back(rpc::read_at(file, pos, transfer_block));
                if (queue.pending()) break;
            }
            if (run(context, peer.exchange(batch, [&](u32 index, rpc::response r) {
                check(r.kind == rpc::result::data);
                auto bytes = r.string();
                auto pos = offset + index * transfer_block;
                check(bytes.size() == transfer_block);
                std::memcpy(buffer.data() + pos, bytes.data(), bytes.size());
                if (pos + bytes.size() == buffer.size()) check(r.number<u8>() == 1);
                r.finish();
            }))) return false;
            offset += batch.size() * transfer_block;
            if (offset < buffer.size()) queue.yield(guard, true);
        }
        return true;
    };
    measure_load(scenario, count, download, [&](usize i) {
        if (scenario == "rpc-watch-ack") {
            auto path = [](usize n) { return "/" + std::to_string(n % (watch_limit + 1)); };
            subscribe(path(i), i >= watch_limit ? path(i - watch_limit) : i + 1 == watch_limit ? "/" : "");
            call(rpc::lookup_request(rpc::lookup::link, path(i) + "/absent"), [&](auto &r) {
                check(r.kind == rpc::result::status && r.number() == 2 && r.string().empty() && r.string().empty());
            });
        } else if (scenario == "rpc-watch-change") {
            auto before = changes.load();
            fs::resize_file("item", i + 1);
            auto until = timer::now() + 3s;
            auto guard = queue.acquire();
            while (changes == before) {
                check(timer::now() < until);
                if (stream.pipe.read_ready()) {
                    check(!run(context, peer.read_event()));
                    continue;
                }
                guard.unlock();
                std::this_thread::sleep_for(2ms);
                guard = queue.acquire();
            }
            exchange(rpc::lookup_request(rpc::lookup::link, "/item"), [&](auto &r) {
                check(r.kind == rpc::result::attrs && r.attributes().size == i + 1);
            });
        } else if (scenario == "rpc-stat") {
            call(rpc::lookup_request(rpc::lookup::link, "/item"), [&](auto &r) {
                check(r.kind == rpc::result::attrs && r.attributes().size == 14);
            });
        } else if (scenario == "rpc-readdir") {
            rpc::request req(rpc::op::list);
            req.string("/");
            listing items;
            call(std::move(req), [&](auto &r) {
                check(r.kind == rpc::result::last || r.kind == rpc::result::page);
                for (auto n = r.number(); n; --n) {
                    auto name = r.string();
                    auto a = r.attributes();
                    items.push_back({str(name), {a.size, a.mtime, false, a.atime, a.mode & 07777}});
                }
            });
            check(items.size() == 2);
        } else if (scenario == "rpc-open-small-read") {
            auto small = open("/item", 14);
            call(rpc::read_at(small, 0, 14), [&](rpc::response &r) {
                check(r.kind == rpc::result::data && r.string() == "short document" && r.number<u8>() == 1);
            });
            close(small);
        } else {
            throw std::invalid_argument("unknown RPC benchmark");
        }
    });
    close(file);
}

struct fixture {
    fs::path original = fs::current_path();
    fs::path root = fs::temp_directory_path() / ("ssho-bench-" + std::to_string(std::random_device{}()));

    fixture() {
        if (!fs::create_directory(root))
            throw std::runtime_error("benchmark directory already exists");
    }
    ~fixture() {
        error_code ec;
        fs::current_path(original, ec);
        fs::remove_all(root, ec);
    }
};

void prepare(bool watching) {
    // Incompressible input keeps Snappy from bypassing the bandwidth limit.
    std::mt19937 rng(42);
    vec<u32> data((2 << 20) / sizeof(u32));
    std::ranges::generate(data, std::ref(rng));
    std::ofstream bulk("bulk", std::ios::binary), item("item", std::ios::binary);
    bulk.exceptions(std::ios::failbit | std::ios::badbit);
    item.exceptions(std::ios::failbit | std::ios::badbit);
    bulk.write(reinterpret_cast<const char *>(data.data()), data.size() * sizeof(u32));
    if (!watching)
        item << "short document";
    bulk.close();
    item.close();
}
} // namespace

void benchmark(str_view scenario, usize count) {
    initialize_network();
    if (scenario.starts_with("rpc-"))
        return measure_rpc(scenario, count);
    auto stream = start_mount_stream(0);
    box<ssh_session_struct, decltype(&ssh_free)> codec(ssh_new(), ssh_free);
    if (!codec)
        throw std::bad_alloc{};
    csio::io_context context{1};
    sftp_mount remote(context, codec.get(), false, paced_read);
    measure(remote, scenario, count);
}
} // namespace ssho

int main(int argc, char **argv) try {
    using namespace ssho;
    if (argc != 4)
        throw std::invalid_argument("usage: ssho-mount-bench EXPORT SCENARIO SAMPLES");
    auto executable = fs::absolute(argv[1]);
    str_view scenario = argv[2], samples = argv[3];
    usize count{};
    auto [end, ec] = std::from_chars(samples.data(), samples.data() + samples.size(), count);
    if (ec != std::errc{} || end != samples.data() + samples.size() || !count)
        throw std::invalid_argument("expected a positive sample count");
    fixture files;
    fs::current_path(files.root);
    prepare(scenario.contains("watch"));
    with_export(executable, scenario, count);
    return 0;
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
