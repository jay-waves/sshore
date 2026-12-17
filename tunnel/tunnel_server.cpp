#include "tunnel_server.hpp"
#include "byte_order.hpp"

#include "stdio_stream.hpp"
#include "tunnel_relay.hpp"
#include "yamux_stream.hpp"

#include <boost/capy/ex/run_async.hpp>
#include <boost/capy/ex/this_coro.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/when_any.hpp>
#include <boost/corosio/connect.hpp>
#include <boost/corosio/resolver.hpp>
#include <boost/corosio/tcp_socket.hpp>
#include <boost/corosio/udp_socket.hpp>
#include <spdlog/spdlog.h>

#include <exception>
#include <memory>
#include <system_error>
#include <type_traits>
#include <utility>

namespace ssho {
namespace {

using stdio_multiplexer = yamux::multiplexer<stdio_stream>;

task<results<>> connect_udp(csio::io_context &context, csio::udp_socket &socket, const str &host,
                            uint16_t port) {
    csio::resolver resolver(context);
    auto [resolve_error, endpoints] = co_await resolver.resolve(host, std::to_string(port));
    if (resolve_error)
        co_return {resolve_error};
    for (const auto &endpoint : endpoints) {
        if (!endpoint.is_v4())
            continue;
        auto [error] = co_await socket.connect(endpoint);
        co_return {error};
    }
    co_return {std::make_error_code(std::errc::address_not_available)};
}

task<results<>> copy_stream_to_udp(csio::udp_socket &socket, stdio_multiplexer::stream &stream) {
    arr<uint8_t, 2> header{};
    arr<uint8_t, 65507> packet{};
    for (;;) {
        auto [header_error, header_size] =
            co_await capy::read(stream, capy::mutable_buffer(header.data(), header.size()));
        if (header_error || header_size != header.size())
            co_return {header_error ? header_error
                                    : std::make_error_code(std::errc::protocol_error)};
        const size_t size = load_uint<uint16_t>(header.data());
        if (size > packet.size())
            co_return {std::make_error_code(std::errc::message_size)};
        auto [read_error, read_size] =
            co_await capy::read(stream, capy::mutable_buffer(packet.data(), size));
        if (read_error || read_size != size)
            co_return {read_error ? read_error : std::make_error_code(std::errc::protocol_error)};
        auto [send_error, send_size] =
            co_await socket.send(capy::const_buffer(packet.data(), size));
        if (send_error || send_size != size)
            co_return {send_error ? send_error : std::make_error_code(std::errc::io_error)};
    }
}

task<results<>> copy_udp_to_stream(csio::udp_socket &socket, stdio_multiplexer::stream &stream) {
    arr<uint8_t, 65507> packet{};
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

task<results<>> relay_udp(csio::io_context &context, csio::udp_socket &socket,
                          stdio_multiplexer::stream &stream) {
    auto outcome = co_await capy::when_any(udp_pump(copy_stream_to_udp(socket, stream)),
                                           udp_pump(copy_udp_to_stream(socket, stream)));
    socket.close();
    stream.reset();
    (void)outcome;
    co_return {error_code{}};
}

task<results<>> connect_target(csio::io_context &context, csio::tcp_socket &socket, const str &host,
                               uint16_t port) {
    csio::resolver resolver(context);
    auto [resolve_error, endpoints] = co_await resolver.resolve(host, std::to_string(port));
    if (resolve_error)
        co_return {resolve_error};
    auto [connect_error, endpoint] = co_await csio::connect(socket, endpoints);
    (void)endpoint;
    co_return {connect_error};
}

task<results<>> serve_stream(csio::io_context &context, stdio_multiplexer::stream stream,
                             str target_host, uint16_t target_port) {
    arr<uint8_t, 3> request{};
    auto [prefix_error, prefix_size] =
        co_await capy::read(stream, capy::mutable_buffer(request.data(), request.size()));
    if (prefix_error || prefix_size != request.size()) {
        stream.reset();
        co_return {prefix_error ? prefix_error : std::make_error_code(std::errc::protocol_error)};
    }
    const uint16_t destination_port = load_uint<uint16_t>(request.data() + 1);
    if ((request[0] != 't' && request[0] != 'u') || destination_port == 0) {
        const uint8_t status = 1;
        (void)co_await capy::write(stream, capy::const_buffer(&status, sizeof(status)));
        stream.reset();
        co_return {std::make_error_code(std::errc::protocol_error)};
    }
    if (request[0] == 'u') {
        csio::udp_socket target(context);
        auto [error] = co_await connect_udp(context, target, target_host, destination_port);
        const uint8_t status = error ? 1 : 0;
        auto [write_error, write_size] =
            co_await capy::write(stream, capy::const_buffer(&status, sizeof(status)));
        if (error || write_error || write_size != 1) {
            target.close();
            stream.reset();
            co_return {error ? error : write_error};
        }
        co_return co_await relay_udp(context, target, stream);
    }
    csio::tcp_socket target(context);
    auto [error] = co_await connect_target(context, target, target_host, destination_port);
    if (error) {
        const uint8_t status = 1;
        (void)co_await capy::write(stream, capy::const_buffer(&status, sizeof(status)));
        stream.reset();
        co_return {error};
    }
    const uint8_t status = 0;
    auto [status_error, status_size] =
        co_await capy::write(stream, capy::const_buffer(&status, sizeof(status)));
    if (status_error || status_size != 1) {
        target.close();
        stream.reset();
        co_return {status_error ? status_error : std::make_error_code(std::errc::io_error)};
    }
    co_return co_await relay(target, stream);
}

task<results<>> accept_streams(csio::io_context &context,
                               std::shared_ptr<stdio_multiplexer> multiplexer, str target_host,
                               uint16_t target_port) {
    (void)target_port;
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
        })(serve_stream(context, std::move(stream), target_host, target_port));
    }
}

} // namespace

task<results<>> run_tunnel_server(csio::io_context &context, str target_host,
                                  uint16_t target_port) {
    stdio_stream transport;
    auto multiplexer = std::make_shared<stdio_multiplexer>(transport, yamux::role::server);
    const auto outcome = co_await capy::when_any(
        multiplexer->run(),
        accept_streams(context, multiplexer, std::move(target_host), target_port));
    error_code error;
    if (outcome.index() == 0)
        error = std::get<0>(outcome);
    multiplexer->shutdown();
    co_return {error};
}

} // namespace ssho
