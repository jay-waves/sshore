#include <winsock2.h>
#include <windows.h>
#include <io.h>
#include "mount_io.hpp"
#include <cerrno>
#include <cstdio>
#include <ios>
#include <atomic>
#include <chrono>
#include <mutex>

namespace ssho {
namespace {
using namespace std::chrono_literals;
// One stdio session per worker. The session lease serializes codec callbacks,
// but WinFsp may dispatch successive calls on different threads.
std::mutex stream_mutex;
DWORD active_thread{};
std::chrono::steady_clock::time_point expires;
std::atomic_bool failed{};

template<class F>
int transfer(F perform) {
    {
        std::lock_guard lock(stream_mutex);
        if (failed)
            return SSH_ERROR;
        active_thread = GetCurrentThreadId();
        expires = std::chrono::steady_clock::now() + 30s;
    }
    const int result = perform();
    std::lock_guard lock(stream_mutex);
    active_thread = 0;
    if (result == SSH_ERROR)
        failed = true;
    return failed ? SSH_ERROR : result;
}
} // namespace

bool mount_stream_failed() { return failed; }

std::jthread start_mount_stream(std::uintptr_t stop_pipe) {
    return std::jthread([stop_pipe](std::stop_token stop) {
        while (!stop.stop_requested()) {
            std::this_thread::sleep_for(50ms);
            std::lock_guard lock(stream_mutex);
            if (!active_thread)
                continue;
            if (!failed && std::chrono::steady_clock::now() < expires &&
                (!stop_pipe || PeekNamedPipe(reinterpret_cast<HANDLE>(stop_pipe), nullptr, 0,
                                             nullptr, nullptr, nullptr)))
                continue;
            if (!failed && std::chrono::steady_clock::now() >= expires)
                std::fputs("SFTP stream timed out\n", stderr);
            failed = true;
            // Retry until the callback returns. Cancellation can race the
            // transition from the header to the body, or the first syscall.
            if (HANDLE thread = OpenThread(THREAD_TERMINATE, FALSE, active_thread)) {
                CancelSynchronousIo(thread);
                CloseHandle(thread);
            }
        }
    });
}

int read_mount_stream(void *data, std::uint32_t size) {
    return transfer([&] {
        auto *next = static_cast<char *>(data);
        DWORD count{};
        for (DWORD left = size; left; left -= count) {
            if (failed || !ReadFile(GetStdHandle(STD_INPUT_HANDLE), next, left, &count, nullptr) || !count)
                return SSH_ERROR;
            next += count;
        }
        return static_cast<int>(size);
    });
}

int write_mount_stream(const void *header, std::uint32_t size, const void *body, std::uint32_t length) {
    return transfer([&] {
        const auto output = GetStdHandle(STD_OUTPUT_HANDLE);
        DWORD count{};
        if (!WriteFile(output, header, size, &count, nullptr) || count != size ||
            (length && (failed || !WriteFile(output, body, length, &count, nullptr) || count != length)))
            return SSH_ERROR;
        return SSH_OK;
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
    if (!PeekNamedPipe(reinterpret_cast<HANDLE>(_get_osfhandle(_fileno(stdin))),
                       nullptr, 0, nullptr, &bytes, nullptr))
        return -1;
    return bytes != 0;
}

void wait_mount_channel(socket_t fd) {
    WSAPOLLFD input{fd, POLLRDNORM, 0};
    if (WSAPoll(&input, 1, 50) == SOCKET_ERROR)
        throw std::ios_base::failure("Cannot poll mount channel");
}
} // namespace ssho
