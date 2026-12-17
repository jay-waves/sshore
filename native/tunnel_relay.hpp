#pragma once

#include "coroutines.hpp"

#include <boost/capy/cond.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/results.hpp>
#include <boost/capy/task.hpp>
#include <boost/capy/when_all.hpp>
#include <boost/corosio/shutdown_type.hpp>
#include <boost/corosio/tcp_socket.hpp>

#include <array>
#include <cstddef>
#include <system_error>
#include <utility>

namespace ssho {

// capy::when_any selects the first success. EOF and I/O errors also end
// a UDP association and must cancel the pump waiting in the other direction.
inline task<results<>> udp_pump(task<results<>> operation) {
    (void)co_await std::move(operation);
    co_return {error_code{}};
}

template <typename Socket, typename Stream>
task<results<>> copy_socket_to_stream(Socket &socket, Stream &stream) {
    arr<std::byte, 64 * 1024> buffer{};
    for (;;) {
        auto [read_error, count] =
            co_await socket.read_some(capy::mutable_buffer(buffer.data(), buffer.size()));
        if (read_error == capy::cond::eof) {
            stream.close_write();
            co_return {error_code{}};
        }
        if (read_error) {
            stream.reset();
            socket.cancel();
            co_return {read_error};
        }
        auto [write_error, written] =
            co_await capy::write(stream, capy::const_buffer(buffer.data(), count));
        if (write_error || written != count) {
            stream.reset();
            socket.cancel();
            co_return {write_error ? write_error : std::make_error_code(std::errc::io_error)};
        }
    }
}

template <typename Socket, typename Stream>
task<results<>> copy_stream_to_socket(Socket &socket, Stream &stream) {
    arr<std::byte, 64 * 1024> buffer{};
    for (;;) {
        auto [read_error, count] =
            co_await stream.read_some(capy::mutable_buffer(buffer.data(), buffer.size()));
        if (read_error == capy::cond::eof) {
            (void)socket.shutdown(csio::shutdown_send);
            co_return {error_code{}};
        }
        if (read_error) {
            stream.reset();
            socket.cancel();
            co_return {read_error};
        }
        auto [write_error, written] =
            co_await capy::write(socket, capy::const_buffer(buffer.data(), count));
        if (write_error || written != count) {
            stream.reset();
            socket.cancel();
            co_return {write_error ? write_error : std::make_error_code(std::errc::io_error)};
        }
    }
}

template <typename Socket, typename Stream> task<results<>> relay(Socket &socket, Stream &stream) {
    auto [error, incoming, outgoing] = co_await capy::when_all(
        copy_socket_to_stream(socket, stream), copy_stream_to_socket(socket, stream));
    (void)incoming;
    (void)outgoing;
    co_return {error};
}

} // namespace ssho
