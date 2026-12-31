#include "probes.hpp"
#include "ssh_channel_stream.hpp"
#include "ssh_client.hpp"
#include <algorithm>
#include <boost/capy/ex/this_coro.hpp>
#include <boost/corosio/wait_type.hpp>
#include <wolfssh/ssh.h>
#include <wolfssh/internal.h>
#include <cstdio>
#include <cstring>
#include <chrono>
#include <climits>

namespace ssho {
namespace {
// The worker return names the SSH event. The session error only supplies
// the cause of WS_ERROR, and an event can coexist with queued output.
int status_of(ssh_session ssh, int rc) {
    return rc == WS_ERROR ? wolfSSH_get_error(ssh) : rc;
}

int drive(ssh_session ssh) {
    const int code = status_of(ssh, wolfSSH_worker(ssh, nullptr));
    // A processed packet can report rekeying until both NEWKEYS arrive.
    return code == WS_REKEYING ? WS_SUCCESS : code;
}

bool progressed(ssh_session ssh, int code) {
    if (code == WS_EXTDATA) {
        byte data[4096];
        while (int n = wolfSSH_extended_data_read(ssh, data, sizeof data)) {
            if (n < 0) break;
            std::fwrite(data, 1, n, stderr);
        }
        return true;
    }
    return code == WS_CHAN_RXD || code == WS_SUCCESS;
}

bool ssh_pending(ssh_session ssh) { return wolfSSH_OutputPending(ssh) != 0; }

} // namespace

// Each connection owns its wolfSSH context until the channel is destroyed.
// Corosio has independent receive and wait operations even on single-wait IOCP.
ssh_channel_stream::ssh_channel_stream(csio::tcp_socket &socket, ssh_session ssh)
    : receive_(ssh->ctx->ioRecvCb), original_input_(wolfSSH_GetIOReadCtx(ssh)), socket_(socket), channel_(ssh) {
    wolfSSH_SetIOReadCtx(ssh, this);
    wolfSSH_SetIORecv(ssh->ctx, [](WOLFSSH *session, void *dst, word32 size, void *ctx) -> int {
        auto &self = *static_cast<ssh_channel_stream *>(ctx);
        auto &data = self.received_;
        if (data.empty()) {
            if (self.input_.active) return WS_CBIO_ERR_WANT_READ;
            return self.receive_(session, dst, size, self.original_input_);
        }
        auto n = std::min<usize>(size, data.size());
        std::memcpy(dst, data.data(), n);
        data = data.subspan(n);
        return static_cast<int>(n);
    });
}

ssh_channel_stream::~ssh_channel_stream() {
    wolfSSH_SetIORecv(channel_->ctx, receive_);
    wolfSSH_SetIOReadCtx(channel_, original_input_);
}

void ssh_channel_stream::cancel() noexcept {
    cancelled_ = true;
    socket_.cancel();
    input_.changed.set();
    output_.changed.set();
}

int ssh_channel_stream::available() {
    auto n = wolfSSH_stream_peek(channel_, nullptr, 1);
    if (n) return n;
    auto code = drive(channel_);
    if (!progressed(channel_, code) && code != WS_WANT_READ && code != WS_WANT_WRITE)
        return -1;
    return wolfSSH_stream_peek(channel_, nullptr, 1);
}

int ssh_channel_stream::finish(int status) {
    const auto ssh = channel_;
    wolfSSH_stream_send_eof(ssh);
    auto deadline = steady_clock::now() + ms(5000);
    while (steady_clock::now() < deadline) {
        auto code = drive(ssh);
        if (code == WS_CHANNEL_CLOSED) break;
        if (progressed(ssh, code) || code == WS_EOF) continue;
        if (code != WS_WANT_WRITE && code != WS_WANT_READ) return transport_lost;
        auto left = std::chrono::ceil<ms>(deadline - steady_clock::now()).count();
        const bool write = code == WS_WANT_WRITE || ssh_pending(ssh);
        if (left <= 0 || !wait_ssh(ssh, write, static_cast<int>(left))) break;
    }
    return wolfSSH_GetExitStatus(ssh) ? 1 : status;
}

template<bool Read>
auto ssh_channel_stream::operation<Read>::step() -> need {
    auto ssh = stream.channel_;
    const auto size = static_cast<u32>(std::min<usize>(buffer.size(), INT_MAX));
    SSHO_ZONE(Read ? "SSH receive" : "SSH send", size);
    for (;;) {
        int n;
        if (count || (ssh_pending(ssh) && !stream.output_.active)) {
            // A positive send accepts the whole framed packet even when the
            // last socket write blocked. Flush it without submitting it twice.
            if (!ssh_pending(ssh)) return need::done;
            n = wolfSSH_SendPacket(ssh);
            if (n == WS_SUCCESS) {
                if (count) return need::done;
                continue;
            }
        } else if constexpr (Read) {
            n = wolfSSH_stream_read(ssh, static_cast<byte *>(buffer.data()), size);
        } else {
            n = wolfSSH_stream_send(ssh, const_cast<byte *>(static_cast<const byte *>(buffer.data())), size);
        }
        if (n > 0) {
            count = static_cast<usize>(n);
            if (ssh_pending(ssh) && (!Read || !stream.output_.active)) return need::output;
            return need::done;
        }
        int code = status_of(ssh, n);
        if (code == WS_WINDOW_FULL || code == WS_REKEYING) {
            code = drive(ssh);
            if (code == WS_EOF && !Read) continue; // Remote half-close.
        }
        if (code == WS_WANT_WRITE) return need::output;
        if (code == WS_WANT_READ) {
            if (ssh_pending(ssh) && !stream.output_.active) return need::output;
            return need::input;
        }
        if (progressed(ssh, code)) continue;
        if (code == WS_EOF || code == WS_CHANNEL_CLOSED) ec = capy::error::eof;
        else ec = std::make_error_code(std::errc::io_error);
        return need::done;
    }
}

template<bool Read>
task<void> ssh_channel_stream::operation<Read>::resume(need state) {
    auto token = co_await capy::this_coro::stop_token;
    do {
        auto &slot = state == need::input ? stream.input_ : stream.output_;
        SSHO_PROBE(begin, ssh_wait, state == need::output, 0, buffer.size());
        if (slot.active) {
            auto [error] = co_await slot.changed.wait();
            ec = error;
        } else {
            slot.active = true;
            slot.changed.clear();
            if (state == need::input) {
                auto &buf = stream.ciphertext_;
                auto [error, n] = co_await stream.socket_.read_some(capy::mutable_buffer(buf.data(), buf.size()));
                stream.received_ = std::span(buf).first(n);
                if (!n) ec = error;
            } else {
                auto [error] = co_await stream.socket_.wait(csio::wait_type::write);
                ec = error;
            }
            slot.active = false;
            slot.changed.set();
        }
        SSHO_PROBE(end, ssh_wait, state == need::output, 0, 0);
        if (stream.cancelled_ || token.stop_requested()) ec = capy::error::canceled;
        if (ec) co_return;
        state = step();
    } while (state != need::done);
}

template struct ssh_channel_stream::operation<true>;
template struct ssh_channel_stream::operation<false>;
} // namespace ssho
