#include <winsock2.h>
#include <windows.h>
#include "mount_io.hpp"
#include "try.hpp"
#include "windows/io_mode.hpp"
#include "windows/timed_io.hpp"
#include "registration_input.hpp"
#include <cstdio>
#include <stdexcept>
#include <atomic>
#include <optional>

namespace ssho {
namespace {
// The session lease serializes codec calls, including header and body writes.
constexpr DWORD timeout_ms = 30000;
// One outstanding read observes lease EOF for both the monitor and RPC waits.
struct lease_watch {
    wil::unique_handle event{CreateEventW(nullptr, TRUE, FALSE, nullptr)};
    OVERLAPPED op{};
    HANDLE pipe{};
    char byte{};

    explicit lease_watch(HANDLE input) {
        if (!event) throw std::system_error(GetLastError(), std::system_category());
        if (!windows::overlapped(input)) throw std::runtime_error("Expected overlapped stop pipe");
        op.hEvent = event.get();
        DWORD count{};
        if (!ReadFile(input, &byte, 1, &count, &op) && GetLastError() == ERROR_IO_PENDING)
            pipe = input;
        else
            SetEvent(event.get());
    }

    ~lease_watch() {
        if (!pipe) return;
        CancelIoEx(pipe, &op);
        DWORD count{};
        GetOverlappedResult(pipe, &op, &count, TRUE);
    }
};
std::optional<lease_watch> control;
wil::unique_handle failure;
std::atomic_bool failed{};

int transfer(auto perform) {
    if (failed) return -1;
    windows::timed_io io(timeout_ms, control ? control->event.get() : nullptr);
    auto result = perform(io);
    if (result) return static_cast<int>(*result);
    if (result.error() == std::errc::timed_out)
        std::fputs("RPC stream timed out\n", stderr);
    failed = true;
    SetEvent(failure.get());
    return -1;
}
} // namespace

bool mount_stream_failed() { return failed; }

void start_mount_stream(std::uintptr_t stop_pipe) {
    failed = false;
    if (!windows::overlapped(GetStdHandle(STD_INPUT_HANDLE)) ||
        !windows::overlapped(GetStdHandle(STD_OUTPUT_HANDLE)))
        throw std::runtime_error("Mount RPC requires overlapped stdin and stdout");
    failure.reset(CreateEventW(nullptr, TRUE, FALSE, nullptr));
    if (!failure) throw std::system_error(GetLastError(), std::system_category());
    control.reset();
    if (stop_pipe) control.emplace(reinterpret_cast<HANDLE>(stop_pipe));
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

bool wait_mount_activity(bool scopes, std::uintptr_t stop_pipe, std::stop_token stop, int timeout) {
    if (scopes) return windows::mount_input().wait(stop, timeout);
    if (stop_pipe) {
        HANDLE events[]{control->event.get(), failure.get()};
        // The peer may close RPC independently of the lease. Check EOF on
        // the existing heartbeat without issuing a competing read.
        return WaitForMultipleObjects(2, events, FALSE, timeout) != WAIT_TIMEOUT || stream_stopped();
    }
    // Standalone RPC has no lease. Only the codec may consume its input.
    if (stream_stopped()) return true;
    return WaitForSingleObject(failure.get(), timeout < 100 ? timeout : 100) != WAIT_TIMEOUT;
}

bool stream_stopped() {
    return !PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE), nullptr, 0, nullptr, nullptr, nullptr);
}

int stdin_available() {
    DWORD bytes{};
    if (!PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE),
                       nullptr, 0, nullptr, &bytes, nullptr))
        return -1;
    return bytes != 0;
}

mount_pipes::mount_pipes(csio::io_context &, bool scopes, std::uintptr_t stop_pipe)
    : scopes_(scopes), stop_pipe_(stop_pipe) {
    if (!scopes) start_mount_stream(stop_pipe);
}

capy::immediate<results<usize>> mount_pipes::read_some(capy::mutable_buffer b) {
    int n = read_mount_stream(b.data(), u32(b.size()));
    if (n <= 0) return {{std::make_error_code(std::errc::io_error), 0}};
    return capy::ready(usize(n));
}

capy::immediate<results<usize>> mount_pipes::write_some(capy::const_buffer b) {
    if (write_mount_stream(b.data(), u32(b.size()), nullptr, 0))
        return {{std::make_error_code(std::errc::io_error), 0}};
    return capy::ready(b.size());
}

bool mount_pipes::wait(std::stop_token stop, int timeout_ms) {
    return wait_mount_activity(scopes_, stop_pipe_, stop, timeout_ms);
}

bool mount_pipes::scope_line(str &line) {
    return bool(std::getline(std::cin, line));
}

void mount_pipes::cancel() {}
void mount_pipes::shutdown() {}
} // namespace ssho
