#include <doctest/doctest.h>
#include "ssh_client.hpp"
#include "tunnel_relay.hpp"
#include "yamux_stream.hpp"
#include <boost/corosio/local_connect_pair.hpp>
#include <boost/corosio/local_stream_socket.hpp>

namespace {
using namespace ssho;
using namespace std::chrono_literals;
using socket_type = csio::local_stream_socket;
using mux = yamux::multiplexer<socket_type>;

struct pair_of_sockets {
    socket_type local, peer;
    explicit pair_of_sockets(csio::io_context &context) : local(context), peer(context) {
        if (auto ec = csio::connect_pair(local, peer)) throw std::system_error(ec);
    }
};

task<results<>> expect_eof(auto &source) {
    std::byte byte{};
    auto [ec, n] = co_await source.read_some(capy::mutable_buffer(&byte, 1));
    if (ec != capy::cond::eof || n) co_return {std::make_error_code(std::errc::protocol_error)};
    co_return {error_code{}};
}

task<results<>> send_tail(auto &dest) {
    // Cross two relay buffer boundaries after receiving FIN.
    vec<std::byte> data(131089, std::byte{0x5a});
    auto [ec, n] = co_await capy::write(dest, capy::const_buffer(data.data(), data.size()));
    if (ec) co_return {ec};
    if (n != data.size()) co_return {std::make_error_code(std::errc::io_error)};
    co_return {error_code{}};
}

task<results<>> receive_tail(auto &source) {
    vec<std::byte> data(131089);
    auto [ec, n] = co_await capy::read(source, capy::mutable_buffer(data.data(), data.size()));
    if (ec) co_return {ec};
    if (n != data.size() || data != vec<std::byte>(data.size(), std::byte{0x5a}))
        co_return {std::make_error_code(std::errc::bad_message)};
    co_return co_await expect_eof(source);
}

task<results<>> respond(auto &source) {
    auto [eof] = co_await expect_eof(source);
    if (eof) co_return {eof};
    auto [ec] = co_await send_tail(source);
    if (ec) co_return {ec};
    if constexpr (requires { source.close_write(); })
        source.close_write();
    else
        co_return {source.shutdown(csio::shutdown_send)};
    co_return {error_code{}};
}

task<results<>> exchange(mux &client, mux &server, pair_of_sockets &tcp, bool peer_first) {
    auto stream = client.open_stream();
    auto [ec, remote] = co_await server.accept_stream();
    if (ec) co_return {ec};
    if (peer_first) {
        remote.close_write();
        auto [error, pump, sent, read] = co_await capy::when_all(
            relay(tcp.local, stream), respond(tcp.peer), receive_tail(remote));
        co_return {error};
    }
    if (auto error = tcp.peer.shutdown(csio::shutdown_send)) co_return {error};
    auto [error, pump, sent, read] = co_await capy::when_all(
        relay(tcp.local, stream), respond(remote), receive_tail(tcp.peer));
    co_return {error};
}

task<results<>> expire(mux &client, mux &server, pair_of_sockets &idle) {
    auto stream = client.open_stream();
    auto [ec, remote] = co_await server.accept_stream();
    if (ec) co_return {ec};
    remote.close_write();
    auto [error] = co_await relay(idle.local, stream, 25ms);
    if (error != capy::cond::timeout) co_return {std::make_error_code(std::errc::protocol_error)};
    // The remote must see reset before the local stream destructor runs.
    co_return co_await expect_eof(remote);
}

task<results<>> exercise(mux &client, mux &server, csio::io_context &context, bool timeout) {
    pair_of_sockets tcp(context), idle(context);
    auto scenario = [&]() -> task<results<>> {
        if (timeout) {
            auto [ec] = co_await expire(client, server, idle);
            if (ec) co_return {ec};
        }
        co_return co_await exchange(client, server, tcp, timeout);
    };
    auto [ec] = co_await csio::timeout(scenario(), 5s);
    client.shutdown();
    server.shutdown();
    co_return {ec};
}

task<results<>> run_pair(csio::io_context &context, bool timeout) {
    pair_of_sockets transport(context);
    mux client(transport.local, yamux::role::client), server(transport.peer, yamux::role::server);
    auto [ec, a, b, test] = co_await capy::when_all(
        client.run(), server.run(), exercise(client, server, context, timeout));
    co_return {ec};
}

TEST_CASE("tunnel-relay: drain after either FIN and isolate a stalled half-close") {
    initialize_network();
    csio::io_context context{1};
    SUBCASE("socket FIN allows a final response") { CHECK(run(context, run_pair(context, false)) == 0); }
    SUBCASE("timeout resets only its stream and a subsequent Yamux FIN allows a tail") {
        CHECK(run(context, run_pair(context, true)) == 0);
    }
}
}
