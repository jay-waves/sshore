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
#include <libssh2.h>

namespace ssho {

class ssh_channel_stream final {
public:
    ssh_channel_stream(csio::tcp_socket &socket, LIBSSH2_SESSION *session, LIBSSH2_CHANNEL *channel)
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
            auto count = libssh2_channel_read_ex(channel_, 0, static_cast<char *>(buffer.data()),
                                                 buffer.size());
            if (count > 0)
                co_return {error_code{}, static_cast<std::size_t>(count)};
            if (count == 0 && libssh2_channel_eof(channel_))
                co_return {capy::error::eof, 0};
            if (count < 0 && count != LIBSSH2_ERROR_EAGAIN)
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
            auto count = libssh2_channel_write_ex(
                channel_, 0, static_cast<const char *>(buffer.data()), buffer.size());
            if (count > 0)
                co_return {error_code{}, static_cast<std::size_t>(count)};
            if (count == 0 && libssh2_channel_eof(channel_))
                co_return {capy::error::eof, 0};
            if (count < 0 && count != LIBSSH2_ERROR_EAGAIN)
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
    // reader may own it, even when libssh2 asks both paths to wait for input.
    task<results<>> wait(bool reader) {
        const int flags = libssh2_session_block_directions(session_);
        if (reader && !(flags & LIBSSH2_SESSION_BLOCK_OUTBOUND)) {
            auto [error] = co_await socket_.wait(csio::wait_type::read);
            co_return {error};
        }
        auto [error] = co_await csio::delay(std::chrono::milliseconds(1));
        co_return {error};
    }

    csio::tcp_socket &socket_;
    LIBSSH2_SESSION *session_;
    LIBSSH2_CHANNEL *channel_;
};

} // namespace ssho
