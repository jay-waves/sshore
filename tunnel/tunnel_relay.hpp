#pragma once

#include "byte_order.hpp"
#include "coroutines.hpp"
#include "probes.hpp"

#include <boost/capy/cond.hpp>
#include <boost/capy/ex/async_event.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/results.hpp>
#include <boost/capy/task.hpp>
#include <boost/capy/when_all.hpp>
#include <boost/corosio/shutdown_type.hpp>
#include <boost/corosio/tcp_socket.hpp>

#include <boost/corosio/timeout.hpp>

#include <array>
#include <chrono>
#include <cstddef>
#include <span>
#include <system_error>
#include <utility>

namespace ssho {

inline constexpr ms quic_queue_limit{10};
inline constexpr usize max_udp_payload = 65507;

task<results<usize>> read_udp_frame(auto &stream, std::span<u8> packet) {
    arr<u8, 2> header{};
    auto [error, count] = co_await capy::read(stream, capy::mutable_buffer(header.data(), header.size()));
    if (error || count != header.size())
        co_return {error ? error : std::make_error_code(std::errc::protocol_error), 0};
    const usize size = load_uint<u16>(header.data());
    if (size > packet.size())
        co_return {std::make_error_code(std::errc::message_size), 0};
    auto [read_error, received] = co_await capy::read(stream, capy::mutable_buffer(packet.data(), size));
    if (read_error || received != size)
        co_return {read_error ? read_error : std::make_error_code(std::errc::protocol_error), 0};
    co_return {error_code{}, size};
}

// Both pumps run on the connection executor. Only the first EOF starts the deadline.
struct relay_shutdown {
    capy::async_event first, drained;

    void half_closed() {
        if (first.is_set()) drained.set();
        else first.set();
    }

    task<results<>> wait(std::chrono::steady_clock::duration timeout) {
        auto [error] = co_await first.wait();
        if (error) co_return {error};
        co_return co_await csio::timeout(drained.wait(), timeout);
    }
};

template <typename Socket, typename Stream>
task<results<>> copy_socket_to_stream(Socket &socket, Stream &stream, relay_shutdown &shutdown) {
    arr<octet, 64 * 1024> buffer{};
    for (;;) {
        auto [read_error, count] =
            co_await socket.read_some(capy::mutable_buffer(buffer.data(), buffer.size()));
        if (read_error == capy::cond::eof) {
            stream.close_write();
            shutdown.half_closed();
            co_return {error_code{}};
        }
        if (read_error) {
            co_return {read_error};
        }
        SSHO_PROBE(begin, tcp_relay, 0, stream.id(), count);
        SSHO_PLOT("TCP to Yamux bytes", count);
        auto [write_error, written] =
            co_await capy::write(stream, capy::const_buffer(buffer.data(), count));
        if (write_error || written != count) {
            co_return {write_error ? write_error : std::make_error_code(std::errc::io_error)};
        }
        SSHO_PROBE(end, tcp_relay, 0, stream.id(), written);
    }
}

template <typename Socket, typename Stream>
task<results<>> copy_stream_to_socket(Socket &socket, Stream &stream, relay_shutdown &shutdown) {
    arr<octet, 64 * 1024> buffer{};
    for (;;) {
        auto [read_error, count] =
            co_await stream.read_some(capy::mutable_buffer(buffer.data(), buffer.size()));
        if (read_error == capy::cond::eof) {
            if (auto ec = socket.shutdown(csio::shutdown_send)) co_return {ec};
            shutdown.half_closed();
            co_return {error_code{}};
        }
        if (read_error) {
            co_return {read_error};
        }
        SSHO_PROBE(begin, tcp_relay, 1, stream.id(), count);
        SSHO_PLOT("Yamux to TCP bytes", count);
        auto [write_error, written] =
            co_await capy::write(socket, capy::const_buffer(buffer.data(), count));
        if (write_error || written != count) {
            co_return {write_error ? write_error : std::make_error_code(std::errc::io_error)};
        }
        SSHO_PROBE(end, tcp_relay, 1, stream.id(), written);
    }
}

template <typename Socket, typename Stream>
task<results<>> relay(Socket &socket, Stream &stream,
                      std::chrono::steady_clock::duration timeout = std::chrono::seconds(60)) {
    relay_shutdown shutdown;
    // when_all stops the sibling operations on the first error, including timeout.
    auto [error, incoming, outgoing, deadline] = co_await capy::when_all(
        copy_socket_to_stream(socket, stream, shutdown),
        copy_stream_to_socket(socket, stream, shutdown), shutdown.wait(timeout));
    if (error) {
        stream.reset();
        socket.cancel();
    }
    co_return {error};
}

} // namespace ssho
