#include "probes.hpp"
#include "ssh_channel_stream.hpp"
#include "ssh_client.hpp"
#include <algorithm>
#include <boost/capy/error.hpp>
#include <boost/corosio/delay.hpp>
#include <boost/corosio/wait_type.hpp>
#include <wolfssh/ssh.h>
#include <cstdio>
#include <chrono>
#include <climits>

namespace ssho {
namespace {
constexpr int channel_eof = -2;

int progress(ssh_session ssh, int rc) {
    if (rc == WS_ERROR) rc = wolfSSH_get_error(ssh);
    if (rc == WS_EXTDATA) {
        byte data[4096];
        while (int n = wolfSSH_extended_data_read(ssh, data, sizeof data)) {
            if (n < 0) break;
            std::fwrite(data, 1, n, stderr);
        }
        return 1;
    }
    switch (rc) {
    case WS_CHAN_RXD:
    case WS_SUCCESS: return 1;
    case WS_WANT_WRITE:
    case WS_WANT_READ:
    case WS_REKEYING: return 0;
    case WS_EOF:
    case WS_CHANNEL_CLOSED: return channel_eof;
    default: return -1;
    }
}

bool ssh_pending(ssh_session ssh) { return wolfSSH_OutputPending(ssh) != 0; }

int ssh_receive(ssh_session ssh, void *data, u32 size) {
    SSHO_ZONE("SSH receive", size);
    for (;;) {
        auto n = wolfSSH_stream_read(ssh, static_cast<byte *>(data), size);
        if (n > 0) return n;
        if (wolfSSH_get_error(ssh) == WS_REKEYING || ssh_pending(ssh))
            n = wolfSSH_worker(ssh, nullptr);
        auto rc = progress(ssh, n);
        if (rc <= 0) return rc;
    }
}

int ssh_send(ssh_session ssh, const void *data, u32 size) {
    SSHO_ZONE("SSH send", size);
    for (;;) {
        auto n = wolfSSH_stream_send(ssh, static_cast<byte *>(const_cast<void *>(data)), size);
        if (n > 0) return n;
        int err = n == WS_ERROR ? wolfSSH_get_error(ssh) : n;
        if (err == WS_WANT_WRITE || err == WS_WANT_READ) return 0;
        if (err != WS_WINDOW_FULL && err != WS_REKEYING) return err == WS_EOF ? channel_eof : -1;
        auto rc = progress(ssh, wolfSSH_worker(ssh, nullptr));
        if (rc <= 0) return rc;
    }
}

} // namespace

int ssh_channel_stream::available() {
    auto n = wolfSSH_stream_peek(channel_, nullptr, 1);
    if (n) return n;
    auto rc = progress(channel_, wolfSSH_worker(channel_, nullptr));
    return rc < 0 ? rc : wolfSSH_stream_peek(channel_, nullptr, 1);
}

int ssh_channel_stream::finish(int status) {
    const auto ssh = channel_;
    wolfSSH_stream_send_eof(ssh);
    auto deadline = steady_clock::now() + ms(5000);
    while (steady_clock::now() < deadline) {
        auto n = wolfSSH_worker(ssh, nullptr);
        if (n == WS_CHANNEL_CLOSED) break;
        auto rc = progress(ssh, n);
        if (rc == -1) return transport_lost;
        if (!rc) wait_ssh(ssh, ssh_pending(ssh), 50);
    }
    return wolfSSH_GetExitStatus(ssh) ? 1 : status;
}

task<results<>> ssh_channel_stream::wait(bool reader) {
    if (reader && !ssh_pending(channel_)) {
        auto [error] = co_await socket_.wait(csio::wait_type::read);
        co_return {error};
    }
    auto [error] = co_await csio::delay(ms(1));
    co_return {error};
}

template<class Buffer>
task<results<std::size_t>> ssh_channel_stream::transfer(Buffer buffer) {
    constexpr bool reading = std::is_same_v<Buffer, capy::mutable_buffer>;
    if (!buffer.size())
        co_return {error_code{}, 0};
    const auto size = static_cast<uint32_t>(std::min<std::size_t>(buffer.size(), INT_MAX));
    for (;;) {
        int count;
        if constexpr (reading) count = ssh_receive(channel_, buffer.data(), size);
        else count = ssh_send(channel_, buffer.data(), size);
        if (count > 0)
            co_return {error_code{}, static_cast<std::size_t>(count)};
        if (count == channel_eof)
            co_return {capy::error::eof, 0};
        if (count < 0)
            co_return {std::make_error_code(std::errc::io_error), 0};
        SSHO_PROBE(begin, ssh_wait, !reading, 0, size);
        auto [error] = co_await wait(reading);
        SSHO_PROBE(end, ssh_wait, !reading, 0, 0);
        if (error)
            co_return {error, 0};
    }
}

template task<results<usize>> ssh_channel_stream::transfer(capy::mutable_buffer);
template task<results<usize>> ssh_channel_stream::transfer(capy::const_buffer);
} // namespace ssho
