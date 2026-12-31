#include <winsock2.h>
#include <windows.h>
#include "mount_io.hpp"
#include "try.hpp"
#include "windows/io_mode.hpp"
#include "windows/timed_io.hpp"
#include <cstdio>
#include <stdexcept>
#include <atomic>

namespace ssho {
namespace {
// The session lease serializes codec calls, including header and body writes.
constexpr DWORD timeout_ms = 30000;
HANDLE control{};
std::atomic_bool failed{};

int transfer(auto perform) {
    if (failed) return -1;
    windows::timed_io io(timeout_ms, control);
    auto result = perform(io);
    if (result) return static_cast<int>(*result);
    if (result.error() == std::errc::timed_out)
        std::fputs("RPC stream timed out\n", stderr);
    failed = true;
    return -1;
}
} // namespace

bool mount_stream_failed() { return failed; }

void start_mount_stream(std::uintptr_t stop_pipe) {
    failed = false;
    if (!windows::overlapped(GetStdHandle(STD_INPUT_HANDLE)) ||
        !windows::overlapped(GetStdHandle(STD_OUTPUT_HANDLE)))
        throw std::runtime_error("Mount RPC requires overlapped stdin and stdout");
    control = reinterpret_cast<HANDLE>(stop_pipe);
}

int read_mount_stream(void *data, std::uint32_t size) {
    return transfer([&](auto &io) -> expected<DWORD> {
        const auto n = io.read(GetStdHandle(STD_INPUT_HANDLE), data, size);
        if (n && !*n) return unexpected_error(std::errc::broken_pipe);
        return n;
    });
}

int write_mount_stream(const void *header, std::uint32_t size, const void *body, std::uint32_t length) {
    return transfer([&](auto &io) -> expected<DWORD> {
        const auto output = GetStdHandle(STD_OUTPUT_HANDLE);
        auto write = [&](const void *data, DWORD bytes) -> expected<DWORD> {
            auto n = io.write(output, data, bytes);
            if (n && *n != bytes) return unexpected_error(std::errc::io_error);
            return n;
        };
        TRY(write(header, size));
        if (length) TRY(write(body, length));
        return 0;
    });
}

bool wait_mount_activity(bool scopes, std::uintptr_t stop_pipe, std::stop_token, int timeout) {
    // The scope pipe is synchronous. Never issue a competing read on the RPC pipe.
    if (scopes ? stdin_available() != 0 : mount_stream_failed() || stream_stopped(stop_pipe))
        return true;
    Sleep(timeout < 100 ? timeout : 100);
    return false;
}

bool stream_stopped(std::uintptr_t stop_pipe) {
    return (stop_pipe && !PeekNamedPipe(reinterpret_cast<HANDLE>(stop_pipe), nullptr, 0, nullptr, nullptr, nullptr))
        || !PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE), nullptr, 0, nullptr, nullptr, nullptr);
}

int stdin_available() {
    DWORD bytes{};
    if (!PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE),
                       nullptr, 0, nullptr, &bytes, nullptr))
        return -1;
    return bytes != 0;
}
} // namespace ssho
