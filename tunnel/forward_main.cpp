#include "byte_order.hpp"
#include "coroutines.hpp"
#include "forward_transport.hpp"
#include "ssh_channel_stream.hpp"
#include "stdio_stream.hpp"
#include "tunnel.hpp"
#include "tunnel_loop.hpp"
#include "tunnel_main.hpp"
#include "tunnel_relay.hpp"

#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/when_all.hpp>
#include <boost/corosio/endpoint.hpp>
#include <boost/corosio/ipv4_address.hpp>
#include <boost/corosio/tcp_socket.hpp>
#include <boost/corosio/timeout.hpp>
#include <boost/corosio/udp_socket.hpp>
#include <cxxopts.hpp>

#include <chrono>
#include <memory>
#include <system_error>
#include <type_traits>
#include <utility>

namespace ssho {
namespace {
task<results<>> copy_stream_to_udp(csio::udp_socket &socket, auto &stream) {
    arr<u8, max_udp_payload> packet{};
    for (;;) {
        auto [frame_error, size] = co_await read_udp_frame(stream, packet);
        if (frame_error)
            co_return {frame_error};
        SSHO_PROBE(begin, udp_relay, 1, stream.id(), size);
        auto [send_error, send_size] =
            co_await socket.send(capy::const_buffer(packet.data(), size));
        if (send_error || send_size != size)
            co_return {send_error ? send_error : errors::io_error};
        SSHO_PROBE(end, udp_relay, 1, stream.id(), size);
    }
}

task<results<>> copy_udp_to_stream(csio::udp_socket &socket, auto &stream, bool quic) {
    arr<octet, max_udp_payload> packet;
    for (;;) {
        auto [receive_error, size] =
            co_await socket.recv(capy::mutable_buffer(packet.data(), packet.size()));
        if (receive_error)
            co_return {receive_error};
        SSHO_PROBE(begin, udp_relay, 0, stream.id(), size);
        const auto expires = quic ? steady_clock::now() + quic_queue_limit : yamux::deadline::max();
        auto [error] = co_await stream.write_datagram(bytes_view(packet).first(size), expires);
        if (error)
            co_return {error};
        SSHO_PROBE(end, udp_relay, 0, stream.id(), size);
    }
}

template<class Socket>
task<results<>> connect_and_relay(csio::io_context &context, auto &stream,
                                  csio::endpoint peer, bool quic = false) {
    Socket target(context);
    auto [error] = co_await csio::timeout(target.connect(peer), std::chrono::seconds(5));
    const uint8_t status = error ? 1 : 0;
    auto [write_error, size] = co_await capy::write(stream, capy::const_buffer(&status, 1));
    if (error || write_error || size != 1) {
        stream.reset();
        if (error)
            co_return {error};
        co_return {write_error ? write_error : errors::io_error};
    }
    if constexpr (std::is_same_v<Socket, csio::tcp_socket>) {
        co_return co_await relay(target, stream);
    } else {
        // Both datagram pumps loop until error. Stop and join the peer before resetting.
        (void)co_await capy::when_all(copy_stream_to_udp(target, stream),
                                     copy_udp_to_stream(target, stream, quic));
        stream.reset();
        co_return {error_code{}};
    }
}

task<results<>> serve_stream(csio::io_context &context, auto stream, csio::ipv4_address host,
                             u8 protocols, bool quic) {
    arr<uint8_t, 3> request{};
    auto [prefix_error, prefix_size] =
        co_await csio::timeout(capy::read(stream, capy::mutable_buffer(request.data(), request.size())),
                              std::chrono::seconds(30));
    if (prefix_error || prefix_size != request.size()) {
        stream.reset();
        co_return {prefix_error ? prefix_error : errors::protocol_error};
    }
    const uint16_t destination_port = load_uint<uint16_t>(request.data() + 1);
    // A remote capture peer only chooses the port within the local grant.
    const auto protocol = request[0] == 't' ? 1 : request[0] == 'u' ? 2 : 0;
    if (!(protocols & protocol) || !destination_port) {
        const uint8_t status = 1;
        (void)co_await capy::write(stream, capy::const_buffer(&status, sizeof(status)));
        stream.reset();
        co_return {errors::protocol_error};
    }
    const csio::endpoint peer(host, destination_port);
    if (request[0] == 'u')
        co_return co_await connect_and_relay<csio::udp_socket>(context, stream, peer, quic);
    co_return co_await connect_and_relay<csio::tcp_socket>(context, stream, peer);
}

template<class Mux>
task<results<>> accept_streams(csio::io_context &context, Mux &mux, tunnel_flows &flows,
                               tunnel_setup &setup, bool *announced) {
    tunnel_start<Mux> startup;
    auto [start_error] = co_await startup.begin(mux, tunnel_role::forward, setup);
    if (start_error) co_return {start_error};
    const csio::ipv4_address host(setup.target);
    auto [ready_error] = co_await startup.confirm(setup.slot, announced);
    if (ready_error) co_return {ready_error};
    for (;;) {
        auto [error, stream] = co_await mux.accept_stream();
        if (error)
            co_return {error};
        flows.launch("Yamux stream", spdlog::level::err)(
            serve_stream(context, std::move(stream), host, setup.mask(), setup.quic()));
    }
}

} // namespace

template<class Transport>
int run_tunnel_server(csio::io_context &context, Transport &transport, tunnel_setup &setup, bool *announced) {
    auto role = announced ? yamux::role::client : yamux::role::server;
    return run_tunnel_loop(context, transport, role, [&](auto &mux, tunnel_flows &flows) {
        return accept_streams(context, mux, flows, setup, announced);
    });
}

cxxopts::Options tunnel_options_for_role() {
    cxxopts::Options options("ssho-forward", "Forward incoming streams to a destination");
    add_forward_options(options);
    return options;
}

int serve_tunnel(const tunnel_options &options) {
    if (auto result = serve_forward_transport(options))
        return *result;
    if (options.peer) {
        csio::io_context context{1};
        stdio_stream transport(context);
        tunnel_setup setup;
        return run_tunnel_server(context, transport, setup, nullptr);
    }
    tunnel_setup setup{options.profile, options.target()};
    setup.resource = options.resource();
    return options.connect("ssho-capture", [&](auto &context, auto &channel, bool &announced) {
        return run_tunnel_server(context, channel, setup, &announced);
    });
}
} // namespace ssho
