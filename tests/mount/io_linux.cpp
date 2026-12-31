#include "mount_loop.hpp"
#include "unique_fd.hpp"
#include <doctest/doctest.h>
#include <chrono>
#include <fcntl.h>
#include <future>
#include <thread>
#include <unistd.h>

namespace {
using namespace ssho;
using namespace std::chrono_literals;

struct redirected_input {
    unique_fd saved{dup(STDIN_FILENO)};
    unique_fd output;
    redirected_input() {
        REQUIRE(saved.value >= 0);
        int fds[2];
        REQUIRE(pipe2(fds, O_CLOEXEC) == 0);
        unique_fd input(fds[0]);
        output = unique_fd(fds[1]);
        REQUIRE(dup2(input.value, STDIN_FILENO) == STDIN_FILENO);
    }
    ~redirected_input() { dup2(saved.value, STDIN_FILENO); }
};

task<int> receive_byte(mount_pipes &pipes, char &byte) {
    auto [ec, n] = co_await pipes.read_some({&byte, 1});
    co_return ec ? -1 : static_cast<int>(n);
}

std::future<int> read_byte(mount_loop &loop, char &byte) {
    auto result = std::make_shared<std::promise<int>>();
    auto future = result->get_future();
    capy::run_async(loop.context.get_executor(), [result](int n) { result->set_value(n); },
                    [result](std::exception_ptr e) { result->set_exception(e); })(receive_byte(loop.pipes, byte));
    return future;
}

TEST_CASE("mount-monitor: lease cancellation and timers progress during a stalled RPC") {
    redirected_input input;
    int fds[2];
    REQUIRE(pipe2(fds, O_CLOEXEC) == 0);
    unique_fd lease(fds[0]), owner(fds[1]);
    csio::io_context context{1};
    char byte{};
    mount_loop loop(context, mount_loop::mode::rpc, lease.value);
    auto pending = read_byte(loop, byte);
    const auto start = std::chrono::steady_clock::now();
    CHECK_FALSE(loop.pipes.wait({}, 20));
    CHECK(pending.wait_for(0ms) == std::future_status::timeout);
    owner = {};
    REQUIRE(pending.wait_for(2s) == std::future_status::ready);
    CHECK(pending.get() < 0);
    CHECK(loop.pipes.wait({}, 500));
    CHECK(std::chrono::steady_clock::now() - start < 2s);
}

TEST_CASE("mount-monitor: partial scope input never blocks shutdown or loses queued lines") {
    redirected_input input;
    csio::io_context context{1};
    mount_loop loop(context, mount_loop::mode::scopes);
    REQUIRE(write(input.output.value, "1234", 4) == 4);
    CHECK_FALSE(loop.pipes.wait({}, 500));
    std::stop_source stop;
    std::jthread cancel([&] {
        std::this_thread::sleep_for(20ms);
        stop.request_stop();
    });
    CHECK_FALSE(loop.pipes.wait(stop.get_token(), 3000));
    CHECK(stop.stop_requested());
    REQUIRE(write(input.output.value, "5678\nabcdefgh\n", 14) == 14);
    str line;
    REQUIRE(loop.pipes.wait({}, 500));
    REQUIRE(loop.pipes.scope_line(line));
    CHECK(line == "12345678");
    REQUIRE(loop.pipes.wait({}, 500));
    REQUIRE(loop.pipes.scope_line(line));
    CHECK(line == "abcdefgh");
}

TEST_CASE("mount-monitor: ignore queued RPC data and wake on shutdown") {
    redirected_input input;
    auto &output = input.output;
    REQUIRE(write(output.value, "x", 1) == 1);
    csio::io_context context{1};
    mount_loop loop(context, mount_loop::mode::rpc);
    CHECK_FALSE(loop.pipes.wait({}, 5));

    std::stop_source stop;
    std::jthread cancel([&] {
        std::this_thread::sleep_for(20ms);
        stop.request_stop();
    });
    const auto start = std::chrono::steady_clock::now();
    CHECK_FALSE(loop.pipes.wait(stop.get_token(), 3000));
    CHECK(stop.stop_requested());
    CHECK(std::chrono::steady_clock::now() - start < 2s);
    char byte{};
    REQUIRE(read_byte(loop, byte).get() == 1);
    CHECK(byte == 'x');
    ssize_t sent{};
    std::jthread sender([&] {
        std::this_thread::sleep_for(20ms);
        sent = write(output.value, "yz", 2);
        output = {};
    });
    REQUIRE(read_byte(loop, byte).get() == 1);
    CHECK(byte == 'y');
    sender.join();
    CHECK(sent == 2);
    CHECK(loop.pipes.wait({}, 500));
    REQUIRE(read_byte(loop, byte).get() == 1);
    CHECK(byte == 'z');
}
} // namespace
