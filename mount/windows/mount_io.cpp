#include <winsock2.h>
#include <windows.h>
#include "mount_io.hpp"
#include "registration_input.hpp"
#include "windows/stream_handle.hpp"
#include <chrono>
#include <iostream>

namespace ssho {
mount_pipes::mount_pipes(csio::io_context &ctx, bool scopes, std::uintptr_t stop_pipe)
    : scopes_(scopes), input_(ctx), output_(ctx), lease_(ctx) {
    if (scopes) return;
    windows::attach(input_, GetStdHandle(STD_INPUT_HANDLE), "assign overlapped stdin");
    windows::attach(output_, GetStdHandle(STD_OUTPUT_HANDLE), "assign overlapped stdout");
    if (!stop_pipe) return;
    windows::attach(lease_, reinterpret_cast<HANDLE>(stop_pipe), "assign mount lease");
    capy::run_async(ctx.get_executor(), shutdown_.get_token())(watch_lease());
}

task<void> mount_pipes::watch_lease() {
    char byte{};
    (void)co_await lease_.read_some(capy::mutable_buffer(&byte, 1));
    if (!shutdown_.stop_requested()) cancel();
}

void mount_pipes::cancel() {
    {
        std::lock_guard lock(mutex_);
        closed_ = true;
    }
    changed_.notify_all();
    input_.cancel();
    output_.cancel();
}

bool mount_pipes::wait(std::stop_token stop, int timeout_ms) {
    if (scopes_) return windows::mount_input().wait(stop, timeout_ms);
    // A standalone peer has no lease to signal shutdown. Bound idle EOF
    // detection to one second without waking managed mounts between heartbeats.
    if (!lease_.is_open() && timeout_ms > 1000) timeout_ms = 1000;
    std::unique_lock lock(mutex_);
    if (changed_.wait_for(lock, stop, std::chrono::milliseconds(timeout_ms),
                          [this] { return closed_; })) return true;
    return !stop.stop_requested() && stream_stopped();
}

bool mount_pipes::scope_line(str &line) {
    return bool(std::getline(std::cin, line));
}

bool stream_stopped() {
    return stdin_available() < 0;
}

int stdin_available() {
    DWORD bytes{};
    if (!PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE), nullptr, 0, nullptr, &bytes, nullptr))
        return -1;
    return bytes != 0;
}
} // namespace ssho
