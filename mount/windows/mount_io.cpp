#include <winsock2.h>
#include <windows.h>
#include "mount_io.hpp"
#include "try.hpp"
#include "windows/io_mode.hpp"
#include "windows/timed_io.hpp"
#include <cstdio>
#include <atomic>

namespace ssho {
namespace {
// The session lease serializes codec calls, including header and body writes.
constexpr DWORD timeout_ms = 30000;
bool async_input{}, async_output{};
HANDLE control{};
std::atomic_bool failed{};

// Only synchronous redirects need thread cancellation. WIL disarms the timer
// and joins its callbacks before the request leaves scope.
struct sync_request {
    DWORD thread = GetCurrentThreadId();
    ULONGLONG deadline = GetTickCount64() + timeout_ms;
    std::atomic_bool active{true};

    static void CALLBACK check(PTP_CALLBACK_INSTANCE, void *context, PTP_TIMER) {
        auto &request = *static_cast<sync_request *>(context);
        if (control && GetTickCount64() < request.deadline &&
            PeekNamedPipe(control, nullptr, 0, nullptr, nullptr, nullptr))
            return;
        if (failed.exchange(true)) return;
        if (GetTickCount64() >= request.deadline)
            std::fputs("RPC stream timed out\n", stderr);
        wil::unique_handle thread(OpenThread(THREAD_TERMINATE, FALSE, request.thread));
        // Cancellation can race entry into the syscall.
        while (request.active && thread && !CancelSynchronousIo(thread.get()))
            Sleep(1);
    }

    expected<DWORD> read(HANDLE input, void *data, DWORD size) {
        DWORD n{};
        if (!ReadFile(input, data, size, &n, nullptr))
            return std::unexpected(error_code(GetLastError(), std::system_category()));
        return n;
    }

    expected<DWORD> write(HANDLE output, const void *data, DWORD size) {
        DWORD n{};
        if (failed || !WriteFile(output, data, size, &n, nullptr))
            return unexpected_error(std::errc::io_error);
        return n;
    }
};

int transfer(bool async, auto perform) {
    if (failed) return -1;
    expected<DWORD> result;
    if (async) {
        windows::timed_io io(timeout_ms, control);
        result = perform(io);
    } else {
        sync_request request;
        wil::unique_threadpool_timer timer(CreateThreadpoolTimer(sync_request::check, &request, nullptr));
        if (!timer) {
            failed = true;
            return -1;
        }
        LARGE_INTEGER delay;
        delay.QuadPart = -10000LL * (control ? 50 : timeout_ms);
        FILETIME due{delay.LowPart, static_cast<DWORD>(delay.HighPart)};
        SetThreadpoolTimer(timer.get(), &due, control ? 50 : 0, 0);
        result = perform(request);
        request.active = false;
    }
    if (!result) {
        if (result.error() == std::errc::timed_out)
            std::fputs("RPC stream timed out\n", stderr);
        failed = true;
    }
    return failed ? -1 : static_cast<int>(*result);
}
} // namespace

bool mount_stream_failed() { return failed; }

void start_mount_stream(std::uintptr_t stop_pipe) {
    failed = false;
    async_input = windows::overlapped(GetStdHandle(STD_INPUT_HANDLE));
    async_output = windows::overlapped(GetStdHandle(STD_OUTPUT_HANDLE));
    control = reinterpret_cast<HANDLE>(stop_pipe);
}

int read_mount_stream(void *data, std::uint32_t size) {
    return transfer(async_input, [&](auto &io) -> expected<DWORD> {
        const auto n = io.read(GetStdHandle(STD_INPUT_HANDLE), data, size);
        if (n && !*n) return unexpected_error(std::errc::broken_pipe);
        return n;
    });
}

int write_mount_stream(const void *header, std::uint32_t size, const void *body, std::uint32_t length) {
    return transfer(async_output, [&](auto &io) -> expected<DWORD> {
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

bool mount_stopped() {
    DWORD available{};
    return !PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE), nullptr, 0, nullptr, &available, nullptr)
           || available != 0;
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
