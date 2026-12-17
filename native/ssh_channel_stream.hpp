#pragma once

#include "coroutines.hpp"

#ifdef _WIN32
#include <winsock2.h>
#endif
#include <boost/capy/buffers.hpp>
#include <boost/capy/error.hpp>
#include <boost/capy/results.hpp>
#include <boost/capy/task.hpp>
#include <boost/corosio/delay.hpp>
#include <boost/corosio/tcp_socket.hpp>
#include <boost/corosio/wait_type.hpp>
#include <chrono>
#include <libssh/libssh.h>

namespace ssho {

class ssh_channel_stream final {
public:
    ssh_channel_stream(csio::tcp_socket &socket, ssh_session session, ssh_channel channel)
        : socket_(socket), session_(session), channel_(channel) {}

    template <class Buffers> task<results<std::size_t>> read_some(const Buffers &buffers) {
        auto it = capy::buffer_sequence_begin(buffers);
        const auto end = capy::buffer_sequence_end(buffers);
        using Buffer = capy::mutable_buffer;
        while (it != end && Buffer(*it).size() == 0)
            ++it;
        if (it == end)
            co_return {error_code{}, 0};
        Buffer buffer(*it);
        for (;;) {
            auto count = ssh_channel_read_nonblocking(channel_, buffer.data(),
                                                      static_cast<uint32_t>(buffer.size()), 0);
            if (count > 0)
                co_return {error_code{}, static_cast<std::size_t>(count)};
            if (count == SSH_EOF || ssh_channel_is_eof(channel_))
                co_return {capy::error::eof, 0};
            if (count < 0 && count != SSH_AGAIN)
                co_return {std::make_error_code(std::errc::io_error), 0};
            auto [error] = co_await wait(true);
            if (error)
                co_return {error, 0};
        }
    }

    template <class Buffers> task<results<std::size_t>> write_some(const Buffers &buffers) {
        auto it = capy::buffer_sequence_begin(buffers);
        const auto end = capy::buffer_sequence_end(buffers);
        using Buffer = capy::const_buffer;
        while (it != end && Buffer(*it).size() == 0)
            ++it;
        if (it == end)
            co_return {error_code{}, 0};
        Buffer buffer(*it);
        for (;;) {
            auto count = ssh_channel_write(channel_, buffer.data(), static_cast<uint32_t>(buffer.size()));
            if (count > 0)
                co_return {error_code{}, static_cast<std::size_t>(count)};
            if (count == SSH_EOF || ssh_channel_is_eof(channel_))
                co_return {capy::error::eof, 0};
            if (count < 0 && count != SSH_AGAIN)
                co_return {std::make_error_code(std::errc::io_error), 0};
            auto [error] = co_await wait(false);
            if (error)
                co_return {error, 0};
        }
    }

    void cancel() noexcept {
        socket_.cancel();
    }

private:
    // Corosio has a single wait operation per Windows socket. Only the
    // reader may own it, even when libssh asks both paths to wait for input.
    task<results<>> wait(bool reader) {
        const int flags = ssh_get_poll_flags(session_);
        if (reader && !(flags & SSH_WRITE_PENDING)) {
            auto [error] = co_await socket_.wait(csio::wait_type::read);
            co_return {error};
        }
        auto [error] = co_await csio::delay(std::chrono::milliseconds(1));
        co_return {error};
    }

    csio::tcp_socket &socket_;
    ssh_session session_;
    ssh_channel channel_;
};

} // namespace ssho
