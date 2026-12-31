#include "mount_io.hpp"
#include <boost/corosio/posix_stream_descriptor.hpp>
#include "mount_protocol.hpp"
#include "unique_fd.hpp"
#include <boost/capy/cond.hpp>
#include <boost/corosio/timeout.hpp>
#include <chrono>
#include <csignal>
#include <fcntl.h>
#include <poll.h>
#include <semaphore>
#include <sys/ioctl.h>
#include <system_error>

namespace ssho {
namespace {

// Stdio survives SSH reconnects. Only the duplicate belongs to Corosio.
void attach(csio::posix_stream_descriptor &stream, int fd) {
    unique_fd copy(fcntl(fd, F_DUPFD_CLOEXEC, 3));
    if (copy.value < 0) throw std::system_error(errno, std::generic_category(), "mount pipe");
    if (auto ec = stream.assign(copy.value)) throw std::system_error(ec);
    copy.release();
}

} // namespace

struct mount_pipes::impl {
    csio::posix_stream_descriptor input, output, lease;
    csio::io_context &context;
    str commands;
    task<bool> activity(int timeout_ms, const mount_pipes &pipes);

    explicit impl(csio::io_context &ctx) : input(ctx), output(ctx), lease(ctx), context(ctx) {}
};

mount_pipes::~mount_pipes() = default;
csio::io_stream &mount_pipes::input() noexcept { return state_->input; }
csio::io_stream &mount_pipes::output() noexcept { return state_->output; }

mount_pipes::mount_pipes(csio::io_context &ctx, bool scopes, std::uintptr_t stop_pipe)
    : scopes_(scopes), state_(std::make_unique<impl>(ctx)) {
    attach(state_->input, STDIN_FILENO);
    if (scopes) return;
    std::signal(SIGPIPE, SIG_IGN);
    attach(state_->output, STDOUT_FILENO);
    if (stop_pipe) {
        attach(state_->lease, static_cast<int>(stop_pipe));
        // Arm before HELLO so lease EOF also interrupts a stalled handshake.
        capy::run_async(ctx.get_executor(), shutdown_.get_token())(watch_lease());
    }
}

task<void> mount_pipes::watch_lease() {
    co_await state_->lease.wait(csio::wait_type::error);
    if (!shutdown_.stop_requested()) cancel();
}

void mount_pipes::cancel() {
    closed_ = true;
    state_->input.cancel();
    state_->output.cancel();
}

task<bool> mount_pipes::impl::activity(int timeout_ms, const mount_pipes &pipes) {
    if (pipes.closed()) co_return true;
    const auto timeout = std::chrono::milliseconds(timeout_ms);
    if (pipes.scopes_) {
        if (commands.contains('\n')) co_return true;
        char chunk[4096];
        auto [ec, n] = co_await csio::timeout(
            input.read_some(capy::mutable_buffer(chunk, sizeof(chunk))), timeout);
        commands.append(chunk, n);
        if (commands.contains('\n') || commands.size() > 8 + max_root) co_return true;
        if (ec == capy::cond::timeout || ec == capy::cond::canceled) co_return false;
        co_return ec || !n;
    }
    // A HUP-only wait can coexist with the codec read without consuming bytes.
    auto [ec] = co_await csio::timeout(input.wait(csio::wait_type::error), timeout);
    co_return pipes.closed() || (ec != capy::cond::timeout && ec != capy::cond::canceled);
}

bool mount_pipes::scope_line(str &line) {
    const auto end = state_->commands.find('\n');
    if (end == str::npos) return false;
    line = state_->commands.substr(0, end);
    state_->commands.erase(0, end + 1);
    return true;
}

bool mount_pipes::wait(std::stop_token stop, int timeout_ms) {
    std::binary_semaphore done{0};
    bool ready = false;
    capy::run_async(state_->context.get_executor(), stop, [&](auto result) noexcept {
        if constexpr (std::is_same_v<decltype(result), bool>) ready = result;
        else ready = true;
        done.release();
    })(state_->activity(timeout_ms, *this));
    done.acquire();
    return ready;
}

bool stream_stopped() {
    // Between SSH sessions there is no running executor. Check EOF once,
    // leaving commands queued during reconnect untouched.
    pollfd input{STDIN_FILENO, 0, 0};
    return poll(&input, 1, 0) > 0;
}

int stdin_available() {
    int bytes{};
    if (ioctl(STDIN_FILENO, FIONREAD, &bytes) < 0) return -1;
    return bytes != 0;
}
} // namespace ssho
