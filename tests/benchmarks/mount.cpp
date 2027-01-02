#include "mount_loop.hpp"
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

using operation_type = void (*)(mount_client &, usize);

operation_type select_operation(str_view name) {
    if (name == "ancestors")
        return [](mount_client &remote, usize i) {
            attrs info{};
            for (auto path : {"/a", "/a/b", "/a/b/c", "/a/b/c/d", "/a/b/c/d/e", "/a/b/c/d/e/f"})
                if (remote.stat(path, info) || !info.directory)
                    throw std::runtime_error("missing ancestor");
            if (remote.stat("/a/b/c/d/e/f/" + std::to_string(i % 100), info) || info.directory)
                throw std::runtime_error("missing child");
        };
    if (name == "watch-change")
        return [](mount_client &remote, usize i) { change_and_wait(remote, i + 1); };
    if (name == "watch-ack")
        return [](mount_client &remote, usize i) {
            // Rotate past the subscription limit to force a new watch each time.
            auto path = "/" + std::to_string(i % (watch_limit + 1)) + "/absent";
            attrs info{};
            if (remote.stat(path, info) != -ENOENT)
                throw std::runtime_error("unexpected watch target");
        };
    if (name == "stat")
        return [](mount_client &remote, usize) {
            attrs info{};
            if (remote.stat("/item", info) || info.filesize != 14)
                throw std::runtime_error("incorrect file size");
        };
    if (name == "readdir")
        return [](mount_client &remote, usize) {
            auto entries = remote.list("/");
            if (!entries || (*entries)->size() != 2)
                throw std::runtime_error("incorrect listing");
        };
    if (name == "open-small-read" || name == "ro-open-small-read")
        return [](mount_client &remote, usize) {
            mount_client::file small{};
            char data[14]{};
            if (remote.open("/item", small) || small.read(0, data, sizeof(data)) != 14 ||
                str_view(data, 14) != "short document")
                throw std::runtime_error("invalid small read");
            small.close();
        };
    throw std::invalid_argument("unknown mount benchmark");
}

void measure_load(str_view scenario, usize count, bool solo, auto read, auto operation) {
    std::atomic<usize> bytes{};
    std::atomic_bool failed{};
    std::jthread download;
    if (!solo) download = std::jthread([&](std::stop_token stop) {
        while (!stop.stop_requested()) {
            if (!read()) {
                failed = true;
                return;
            }
            bytes += 2 << 20;
        }
    });
    while (!solo && !bytes && !failed)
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
    if (download.joinable()) download.join();
    if (failed) throw std::runtime_error("bulk download failed");
    std::ranges::sort(samples);
    const auto seconds = std::chrono::duration<double>(elapsed).count();
    std::cerr << (solo ? "solo-" : "") << scenario << "  n=" << count << "  ns/op=" << seconds * 1e9 / count
              << "  bulk-MiB/s=" << transferred / seconds / (1 << 20);
    if (scenario == "bulk" || scenario == "sequential" || scenario == "ro-sequential")
        std::cerr << "  read-MiB/s=" << 2.0 * count / seconds;
    for (auto p : {50, 95, 99})
        std::cerr << "  p" << p << "-ms=" << samples[(p * count - 1) / 100] / 1e6;
    std::cerr << '\n';
}

void measure(mount_client &remote, str_view scenario, usize count, bool solo) {
    if (scenario == "watch-ack") {
        for (usize i = 0; i < std::min(count, watch_limit + 1); ++i)
            fs::create_directory(std::to_string(i));
    }
    attrs info{};
    if (scenario.contains("watch") &&
        (remote.stat("/item", info) || info.filesize))
        throw std::runtime_error("missing directory subscription");
    mount_client::file file{};
    if (remote.open("/bulk", file))
        throw std::runtime_error("cannot open bulk file after watch");
    str buffer(2 << 20, 0);
    auto read = [&] { return file.read(0, buffer.data(), buffer.size()) == int(buffer.size()); };
    if (scenario == "bulk" || scenario == "sequential" || scenario == "ro-sequential") {
        str expected(buffer.size(), 0);
        if (!std::ifstream("bulk", std::ios::binary).read(expected.data(), expected.size()))
            throw std::runtime_error("missing bulk fixture");
        measure_load(scenario, count, solo, read, [&](usize) {
            const int page = scenario == "bulk" ? int(expected.size()) : 4096;
            str actual(expected.size(), 0);
            for (usize pos = 0; pos < actual.size(); pos += page)
                if (file.read(pos, actual.data() + pos, page) != page)
                    throw std::runtime_error("short sequential read");
            if (actual != expected) throw std::runtime_error("incorrect sequential data");
        });
    } else {
        const auto operation = select_operation(scenario);
        measure_load(scenario, count, solo, read, [&](usize i) { operation(remote, i); });
    }
    file.close();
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

task<results<usize>> paced_read(mount_pipes &pipes, capy::mutable_buffer buffer) {
    auto [ec, n] = co_await pipes.read_some(buffer);
    if (n) pace(n);
    co_return {ec, n};
}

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
    csio::io_context context{1};
    const bool solo = scenario.starts_with("solo-");
    if (solo) scenario.remove_prefix(5);
    mount_loop loop(context, mount_loop::mode::rpc);
    if (!solo) loop.read_filter = paced_read;
    mount_client remote(loop);
    measure(remote, scenario, count, solo);
}
} // namespace ssho

int main(int argc, char **argv) try {
    using namespace ssho;
    if (argc != 4)
        throw std::invalid_argument("usage: ssho-mount-bench EXPORT [solo-]SCENARIO SAMPLES");
    auto executable = fs::absolute(argv[1]);
    str_view scenario = argv[2], samples = argv[3];
    usize count{};
    auto [end, ec] = std::from_chars(samples.data(), samples.data() + samples.size(), count);
    if (ec != std::errc{} || end != samples.data() + samples.size() || !count)
        throw std::invalid_argument("expected a positive sample count");
    mount_fixture files;
    fs::current_path(files.root);
    prepare(scenario.contains("watch"));
    if (scenario.ends_with("ancestors")) {
        fs::create_directories("a/b/c/d/e/f");
        for (int i = 0; i < 100; ++i)
            std::ofstream("a/b/c/d/e/f/" + std::to_string(i)).close();
    }
    const bool readonly = scenario.contains("watch") || scenario.contains("ro-");
    with_export(executable, {.readonly = readonly, .samples = count}, [&] { benchmark(scenario, count); });
    return 0;
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
