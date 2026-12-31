#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include <doctest/doctest.h>
#include "stdio_stream.hpp"
#include "mount_io.hpp"
#include <thread>
#include "windows/pipe.hpp"
#include "windows/timed_io.hpp"
#include "windows/registration_input.hpp"
#include <boost/capy/cond.hpp>
#include <boost/corosio/timeout.hpp>

namespace {
using namespace ssho;
using namespace std::chrono_literals;

auto redirect(const windows::pipe_endpoint &child) {
    const auto input = GetStdHandle(STD_INPUT_HANDLE);
    const auto output = GetStdHandle(STD_OUTPUT_HANDLE);
    auto restore = wil::scope_exit([input, output] {
        SetStdHandle(STD_INPUT_HANDLE, input);
        SetStdHandle(STD_OUTPUT_HANDLE, output);
    });
    REQUIRE(SetStdHandle(STD_INPUT_HANDLE, child.read.get()));
    if (child.write) REQUIRE(SetStdHandle(STD_OUTPUT_HANDLE, child.write.get()));
    return restore;
}

task<results<>> exercise(stdio_stream &stream, windows::pipe_endpoint &peer) {
    char byte{};
    const capy::mutable_buffer buffer(&byte, 1);
    const auto invalid = std::make_error_code(std::errc::protocol_error);
    auto [ec, n] = co_await csio::timeout(stream.read_some(buffer), 25ms);
    if (ec != capy::cond::timeout || n) co_return {invalid};

    // A cancelled request must not consume the next byte.
    windows::timed_io io(1000);
    auto sent = io.write(peer.write.get(), "x", 1);
    if (!sent || *sent != 1) co_return {invalid};
    auto [read_error, count] = co_await stream.read_some(buffer);
    if (read_error || count != 1 || byte != 'x') co_return {invalid};
    auto [write_error, written] = co_await stream.write_some(capy::const_buffer(&byte, 1));
    if (write_error || written != 1) co_return {invalid};
    byte = 0;
    auto received = io.read(peer.read.get(), &byte, 1);
    if (!received || *received != 1 || byte != 'x') co_return {invalid};
    peer.write.reset();
    auto [end, remaining] = co_await stream.read_some(buffer);
    co_return {end == capy::cond::eof && !remaining ? error_code{} : invalid};
}

TEST_CASE("windows-stdio: timeout, reuse, duplex traffic and EOF") {
    auto pipes = windows::make_pipe_pair(windows::child_io::overlapped);
    REQUIRE(pipes);
    auto restore = redirect(pipes->child);
    csio::io_context context{1};
    stdio_stream stream(context);
    CHECK(run(context, exercise(stream, pipes->parent)) == 0);
}

TEST_CASE("windows-stdio: reject synchronous worker input before issuing I/O") {
    auto pipes = windows::make_pipe_pair(windows::child_io::synchronous);
    REQUIRE(pipes);
    auto restore = redirect(pipes->child);
    csio::io_context context{1};
    CHECK_THROWS_AS(stdio_stream(context, true), std::system_error);
    CHECK_THROWS_AS(start_mount_stream(0), std::runtime_error);
}

TEST_CASE("windows-stdio: timed read drains cancellation before returning") {
    auto pipes = windows::make_pipe_pair(windows::child_io::synchronous);
    REQUIRE(pipes);
    char byte{};
    const auto input = pipes->parent.read.get();
    auto result = windows::timed_io(5).read(input, &byte, 1);
    REQUIRE_FALSE(result);
    CHECK(result.error() == std::errc::timed_out);
    DWORD n{};
    REQUIRE(WriteFile(pipes->child.write.get(), "b", 1, &n, nullptr));
    CHECK(windows::timed_io(1000).read(input, &byte, 1).value() == 1);
    CHECK(byte == 'b');
}

TEST_CASE("windows-stdio: scope input survives cancellation and buffered commands") {
    auto pipes = windows::make_pipe_pair(windows::child_io::overlapped);
    REQUIRE(pipes);
    auto restore = redirect(pipes->child);
    windows::registration_input input;
    CHECK_FALSE(input.wait({}, 5));
    std::stop_source stop;
    std::jthread cancel([&] {
        std::this_thread::sleep_for(20ms);
        stop.request_stop();
    });
    CHECK_FALSE(input.wait(stop.get_token(), 3000));
    CHECK(stop.stop_requested());
    REQUIRE(windows::timed_io(1000).write(pipes->parent.write.get(), "test\nmount\n", 11).value() == 11);
    std::string line;
    REQUIRE(std::getline(std::cin, line).good());
    CHECK(line == "test");
    REQUIRE(input.wait({}, 0));
    REQUIRE(std::getline(std::cin, line).good());
    CHECK(line == "mount");
    pipes->parent.write.reset();
    CHECK(input.wait({}, 500));
    CHECK_FALSE(std::getline(std::cin, line).good());
}

TEST_CASE("windows-stdio: closing mount control interrupts a blocked read") {
    auto pipes = windows::make_pipe_pair(windows::child_io::overlapped);
    REQUIRE(pipes);
    wil::unique_hfile control, stop;
    REQUIRE(windows::pipe_channel(control, stop, FILE_FLAG_OVERLAPPED, 0));
    auto restore = redirect(pipes->child);
    start_mount_stream(reinterpret_cast<uintptr_t>(control.get()));
    CHECK_FALSE(wait_mount_activity(false, reinterpret_cast<uintptr_t>(control.get()), {}, 0));
    std::jthread close([&] {
        std::this_thread::sleep_for(20ms);
        stop.reset();
    });
    char byte{};
    const auto start = steady_clock::now();
    CHECK(read_mount_stream(&byte, 1) == -1);
    CHECK(mount_stream_failed());
    CHECK(steady_clock::now() - start < 2s);
    CHECK(wait_mount_activity(false, reinterpret_cast<uintptr_t>(control.get()), {}, 0));
    start_mount_stream(0);
}

TEST_CASE("windows-stdio: heartbeat detects idle RPC EOF with a live lease") {
    auto pipes = windows::make_pipe_pair(windows::child_io::overlapped);
    REQUIRE(pipes);
    auto restore = redirect(pipes->child);
    wil::unique_hfile control, stop;
    REQUIRE(windows::pipe_channel(control, stop, FILE_FLAG_OVERLAPPED, 0));
    const auto handle = reinterpret_cast<uintptr_t>(control.get());
    start_mount_stream(handle);
    pipes->parent.write.reset();
    CHECK(wait_mount_activity(false, handle, {}, 0));
    CHECK_FALSE(mount_stream_failed());
    start_mount_stream(0);
}
}
