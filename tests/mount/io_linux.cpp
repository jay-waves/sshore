#include "mount_io.hpp"
#include "unique_fd.hpp"
#include <doctest/doctest.h>
#include <chrono>
#include <thread>
#include <unistd.h>

namespace {
using namespace ssho;
using namespace std::chrono_literals;

TEST_CASE("mount-monitor: distinguish control input from RPC data and wake on shutdown") {
    int fds[2];
    REQUIRE(pipe(fds) == 0);
    unique_fd input(fds[0]), output(fds[1]);
    struct restore_input {
        unique_fd saved{dup(STDIN_FILENO)};
        ~restore_input() { dup2(saved.value, STDIN_FILENO); }
    } restore;
    REQUIRE(restore.saved.value >= 0);
    REQUIRE(dup2(input.value, STDIN_FILENO) == STDIN_FILENO);
    REQUIRE(write(output.value, "x", 1) == 1);
    CHECK_FALSE(wait_mount_activity(false, 0, {}, 0));
    CHECK(wait_mount_activity(true, 0, {}, 0));

    std::stop_source stop;
    std::jthread cancel([&] {
        std::this_thread::sleep_for(20ms);
        stop.request_stop();
    });
    const auto start = std::chrono::steady_clock::now();
    CHECK_FALSE(wait_mount_activity(false, 0, stop.get_token(), 3000));
    CHECK(stop.stop_requested());
    CHECK(std::chrono::steady_clock::now() - start < 2s);
    output = {};
    CHECK(wait_mount_activity(false, 0, {}, 0));
    char byte{};
    REQUIRE(read(STDIN_FILENO, &byte, 1) == 1);
    CHECK(byte == 'x');
}
} // namespace
