#pragma once
#include "tunnel_server.hpp"
#include "byte_order.hpp"

#include "stdio_stream.hpp"
#include "ssh_channel_stream.hpp"
#include "tunnel_relay.hpp"
#include "yamux_stream.hpp"
#include "tunnel_start.hpp"
#include <boost/corosio/ipv4_address.hpp>

#include <boost/capy/ex/run_async.hpp>
#include <boost/capy/ex/this_coro.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/when_any.hpp>
#include <boost/capy/when_all.hpp>
#include <boost/corosio/endpoint.hpp>
#include <boost/corosio/tcp_socket.hpp>
#include <boost/corosio/timeout.hpp>
#include <chrono>
#include <boost/corosio/udp_socket.hpp>
#include <spdlog/spdlog.h>

#include <exception>
#include <memory>
#include <system_error>
#include <type_traits>
#include <utility>

namespace ssho {
namespace {
struct tunnel_target {
    csio::ipv4_address host;
    u8 protocols;
};

task<results<>> copy_stream_to_udp(csio::udp_socket &socket, auto &stream) {
    arr<u8, max_udp_payload> packet{};
    for (;;) {
        auto [frame_error, size] = co_await read_udp_frame(stream, packet);
        if (frame_error)
            co_return {frame_error};
        auto [send_error, send_size] =
            co_await socket.send(capy::const_buffer(packet.data(), size));
        if (send_error || send_size != size)
            co_return {send_error ? send_error : std::make_error_code(std::errc::io_error)};
    }
}

task<results<>> copy_udp_to_stream(csio::udp_socket &socket, auto &stream) {
    arr<u8, max_udp_payload> packet{};
    for (;;) {
        auto [receive_error, size] =
            co_await socket.recv(capy::mutable_buffer(packet.data(), packet.size()));
        if (receive_error)
            co_return {receive_error};
        arr<uint8_t, 2> header{};
        store_uint(header.data(), static_cast<uint16_t>(size));
        auto [header_error, header_size] =
            co_await capy::write(stream, capy::const_buffer(header.data(), header.size()));
        if (header_error || header_size != header.size())
            co_return {header_error ? header_error : std::make_error_code(std::errc::io_error)};
        auto [write_error, write_size] =
            co_await capy::write(stream, capy::const_buffer(packet.data(), size));
        if (write_error || write_size != size)
            co_return {write_error ? write_error : std::make_error_code(std::errc::io_error)};
    }
}

template<class Socket>
task<results<>> connect_and_relay(csio::io_context &context, auto &stream, csio::endpoint peer) {
    Socket target(context);
    auto [error] = co_await csio::timeout(target.connect(peer), std::chrono::seconds(5));
    const uint8_t status = error ? 1 : 0;
    auto [write_error, size] = co_await capy::write(stream, capy::const_buffer(&status, 1));
    if (error || write_error || size != 1) {
        stream.reset();
        if (error)
            co_return {error};
        co_return {write_error ? write_error : std::make_error_code(std::errc::io_error)};
    }
    if constexpr (std::is_same_v<Socket, csio::tcp_socket>) {
        co_return co_await relay(target, stream);
    } else {
        // Both datagram pumps loop until error. Stop and join the peer before resetting.
        (void)co_await capy::when_all(copy_stream_to_udp(target, stream),
                                     copy_udp_to_stream(target, stream));
        stream.reset();
        co_return {error_code{}};
    }
}

task<results<>> serve_stream(csio::io_context &context, auto stream, tunnel_target destination) {
    arr<uint8_t, 3> request{};
    auto [prefix_error, prefix_size] =
        co_await csio::timeout(capy::read(stream, capy::mutable_buffer(request.data(), request.size())),
                              std::chrono::seconds(30));
    if (prefix_error || prefix_size != request.size()) {
        stream.reset();
        co_return {prefix_error ? prefix_error : std::make_error_code(std::errc::protocol_error)};
    }
    const uint16_t destination_port = load_uint<uint16_t>(request.data() + 1);
    // A remote capture peer only chooses the port within the local grant.
    const auto protocol = request[0] == 't' ? 1 : request[0] == 'u' ? 2 : 0;
    if (!(destination.protocols & protocol) || !destination_port) {
        const uint8_t status = 1;
        (void)co_await capy::write(stream, capy::const_buffer(&status, sizeof(status)));
        stream.reset();
        co_return {std::make_error_code(std::errc::protocol_error)};
    }
    const csio::endpoint peer(destination.host, destination_port);
    if (request[0] == 'u')
        co_return co_await connect_and_relay<csio::udp_socket>(context, stream, peer);
    co_return co_await connect_and_relay<csio::tcp_socket>(context, stream, peer);
}

task<results<>> accept_streams(csio::io_context &context,
                               auto multiplexer, tunnel_setup &setup, bool *announced) {
    tunnel_start<typename decltype(multiplexer)::element_type> startup;
    auto [start_error] = co_await startup.begin(*multiplexer, tunnel_role::forward, setup);
    if (start_error) {
        multiplexer->shutdown(start_error);
        co_return {start_error};
    }
    tunnel_target target{csio::ipv4_address(setup.target), setup.mask()};
    auto [ready_error] = co_await startup.confirm(setup.slot, announced);
    if (ready_error) {
        multiplexer->shutdown(ready_error);
        co_return {ready_error};
    }
    auto executor = co_await capy::this_coro::executor;
    for (;;) {
        auto [error, stream] = co_await multiplexer->accept_stream();
        if (error)
            co_return {error};
        capy::run_async(executor, [multiplexer](auto result) noexcept {
            using Result = std::decay_t<decltype(result)>;
            if constexpr (std::is_same_v<Result, std::exception_ptr>) {
                if (result)
                    spdlog::error("Yamux stream raised an exception");
            } else if (std::get<0>(result)) {
                spdlog::error("Yamux stream failed: {}", std::get<0>(result).message());
            }
        })(serve_stream(context, std::move(stream), target));
    }
}

} // namespace

template<class Transport>
task<results<>> run_tunnel_server(csio::io_context &context, Transport &transport, tunnel_setup &setup, bool *announced) {
    auto mux = std::make_shared<yamux::multiplexer<Transport>>(
        transport, announced ? yamux::role::client : yamux::role::server);
    (void)co_await capy::when_any(mux->run(), accept_streams(context, mux, setup, announced));
    auto error = mux->failure();
    mux->shutdown();
    if (error == capy::error::eof)
        error.clear();
    co_return {error};
}

} // namespace ssho
