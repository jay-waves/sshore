#include "mount_io.hpp"
#include "mount_protocol.hpp"
#include "unique_fd.hpp"
#include <boost/capy/cond.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/corosio/timeout.hpp>
#include <chrono>
#include <csignal>
#include <cstdio>
#include <fcntl.h>
#include <poll.h>
#include <semaphore>
#include <sys/ioctl.h>
#include <system_error>

namespace ssho {
namespace {
using namespace std::chrono_literals;

// Stdio survives SSH reconnects. Only the duplicate belongs to Corosio.
void attach(csio::posix_stream_descriptor &stream, int fd) {
    unique_fd copy(fcntl(fd, F_DUPFD_CLOEXEC, 3));
    if (copy.value < 0) throw std::system_error(errno, std::generic_category(), "mount pipe");
    if (auto ec = stream.assign(copy.value)) throw std::system_error(ec);
    copy.release();
}

int transferred(error_code ec, usize size) {
    if (ec == capy::cond::timeout) std::fputs("RPC stream timed out\n", stderr);
    return ec ? -1 : static_cast<int>(size);
}
} // namespace

mount_pipes::mount_pipes(csio::io_context &ctx, bool scopes, std::uintptr_t stop_pipe)
    : scopes_(scopes), context_(ctx), input_(ctx), output_(ctx), lease_(ctx) {
    attach(input_, STDIN_FILENO);
    if (scopes) return;
    std::signal(SIGPIPE, SIG_IGN);
    attach(output_, STDOUT_FILENO);
    if (stop_pipe) {
        attach(lease_, static_cast<int>(stop_pipe));
        // Arm before HELLO so lease EOF also interrupts a stalled handshake.
        capy::run_async(ctx.get_executor(), shutdown_.get_token())(watch_lease());
    }
}

task<void> mount_pipes::watch_lease() {
    co_await lease_.wait(csio::wait_type::error);
    if (!shutdown_.stop_requested()) cancel();
}

void mount_pipes::shutdown() { shutdown_.request_stop(); }

void mount_pipes::cancel() {
    closed_ = true;
    input_.cancel();
    output_.cancel();
}

task<int> mount_pipes::read(void *data, u32 size) {
    if (closed_) co_return -1;
    auto [ec, n] = co_await csio::timeout(input_.read_some(capy::mutable_buffer(data, size)), 30s);
    co_return transferred(ec, n);
}

task<int> mount_pipes::write(const void *data, u32 size) {
    if (closed_) co_return -1;
    auto [ec, n] = co_await csio::timeout(capy::write(output_, capy::const_buffer(data, size)), 30s);
    co_return transferred(ec, n);
}

task<bool> mount_pipes::activity(int timeout_ms) {
    if (closed_) co_return true;
    const auto timeout = std::chrono::milliseconds(timeout_ms);
    if (scopes_) {
        if (commands_.contains('\n')) co_return true;
        char chunk[4096];
        auto [ec, n] = co_await csio::timeout(
            input_.read_some(capy::mutable_buffer(chunk, sizeof(chunk))), timeout);
        commands_.append(chunk, n);
        if (commands_.contains('\n') || commands_.size() > 8 + max_root) co_return true;
        if (ec == capy::cond::timeout || ec == capy::cond::canceled) co_return false;
        co_return ec || !n;
    }
    // A HUP-only wait can coexist with the codec read without consuming bytes.
    auto [ec] = co_await csio::timeout(input_.wait(csio::wait_type::error), timeout);
    co_return closed_ || (ec != capy::cond::timeout && ec != capy::cond::canceled);
}

bool mount_pipes::scope_line(str &line) {
    const auto end = commands_.find('\n');
    if (end == str::npos) return false;
    line = commands_.substr(0, end);
    commands_.erase(0, end + 1);
    return true;
}

bool mount_pipes::wait(std::stop_token stop, int timeout_ms) {
    std::binary_semaphore done{0};
    bool ready = false;
    capy::run_async(context_.get_executor(), stop, [&](auto result) noexcept {
        if constexpr (std::is_same_v<decltype(result), bool>) ready = result;
        else ready = true;
        done.release();
    })(activity(timeout_ms));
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
