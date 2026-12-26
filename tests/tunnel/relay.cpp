#include <doctest/doctest.h>
#include "ssh_client.hpp"
#include "tunnel_relay.hpp"
#include "tunnel_start.hpp"
#include "yamux_stream.hpp"
#include <boost/corosio/local_connect_pair.hpp>
#include <boost/corosio/local_stream_socket.hpp>
#include <boost/corosio/tcp_acceptor.hpp>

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

enum class scenario { fin, stalled, role, version, reverse, startup_timeout, tcp_timeout };

task<results<>> handshake(mux &client, mux &server, scenario test) {
    tunnel_start<mux> initiator, receiver;
    tunnel_setup request{}, received{};
    const auto invalid = std::make_error_code(std::errc::protocol_error);
    if (test == scenario::role || test == scenario::version) {
        arr<u8, 7> packet{1, u8(tunnel_role::forward), 1, 127, 0, 0, 1};
        if (test == scenario::role)
            packet[1] = u8(tunnel_role::capture);
        else
            packet[0] = 2;
        auto channel = client.open_stream(std::as_bytes(std::span(packet)));
        auto [ec] = co_await receiver.begin(server, tunnel_role::forward, received);
        co_return {ec == invalid ? error_code{} : invalid};
    }
    request.profile = 1;
    request.resource = str(64, 'a');
    if (test == scenario::startup_timeout) {
        const auto start = std::chrono::steady_clock::now();
        auto [ec] = co_await initiator.begin(client, tunnel_role::forward, request);
        CHECK(std::chrono::steady_clock::now() - start >= 29s);
        co_return {ec == capy::cond::timeout ? error_code{} : invalid};
    }
    bool ready = false;
    auto capture = [&]() -> task<results<>> {
        auto [ec] = co_await receiver.begin(server, tunnel_role::capture, received);
        if (ec) co_return {ec};
        CHECK(received.resource == request.resource);
        CHECK(received.profile == 1);
        ready = true;
        co_return co_await receiver.confirm(42, nullptr);
    };
    auto [ec, sent, accepted] = co_await capy::when_all(
        initiator.begin(client, tunnel_role::forward, request), capture());
    if (ec) co_return {ec};
    CHECK(ready);
    CHECK(request.slot == 42);
    auto flow = server.open_stream();
    auto [error, remote] = co_await client.accept_stream();
    if (error) co_return {error};
    CHECK(flow.id() == 2);
    CHECK(remote.id() == flow.id());
    co_return {error_code{}};
}

task<results<>> tcp_expiry(mux &client, mux &server, csio::io_context &context) {
    csio::tcp_acceptor listener(context);
    if (auto ec = listener.open()) co_return {ec};
    if (auto ec = listener.bind({csio::ipv4_address::loopback(), 0})) co_return {ec};
    if (auto ec = listener.listen()) co_return {ec};
    csio::tcp_socket peer(context);
    auto [connected] = co_await peer.connect(listener.local_endpoint());
    if (connected) co_return {connected};
    auto [accepted, socket] = co_await listener.accept();
    if (accepted) co_return {accepted};
    auto stream = client.open_stream();
    auto [ec, remote] = co_await server.accept_stream();
    if (ec) co_return {ec};
    remote.close_write();
    const auto start = std::chrono::steady_clock::now();
    auto [error] = co_await relay(socket, stream);
    CHECK(std::chrono::steady_clock::now() - start >= 59s);
    if (error != capy::cond::timeout) co_return {std::make_error_code(std::errc::protocol_error)};
    co_return co_await expect_eof(remote);
}

task<results<>> exercise(mux &client, mux &server, csio::io_context &context, scenario test) {
    pair_of_sockets tcp(context), idle(context);
    auto perform = [&]() -> task<results<>> {
        if (test == scenario::tcp_timeout) co_return co_await tcp_expiry(client, server, context);
        if (test != scenario::fin && test != scenario::stalled)
            co_return co_await handshake(client, server, test);
        if (test == scenario::stalled) {
            auto [ec] = co_await expire(client, server, idle);
            if (ec) co_return {ec};
        }
        co_return co_await exchange(client, server, tcp, test == scenario::stalled);
    };
    auto limit = test == scenario::tcp_timeout ? 65s : test == scenario::startup_timeout ? 35s : 5s;
    auto [ec] = co_await csio::timeout(perform(), limit);
    client.shutdown();
    server.shutdown();
    co_return {ec};
}

task<results<>> run_pair(csio::io_context &context, scenario which) {
    pair_of_sockets transport(context);
    mux client(transport.local, yamux::role::client), server(transport.peer, yamux::role::server);
    auto [ec, a, b, test] = co_await capy::when_all(
        client.run(), server.run(), exercise(client, server, context, which));
    co_return {ec};
}

TEST_CASE("tunnel-relay: drain after either FIN and isolate a stalled half-close") {
    initialize_network();
    csio::io_context context{1};
    SUBCASE("socket FIN allows a final response") { CHECK(run(context, run_pair(context, scenario::fin)) == 0); }
    SUBCASE("timeout resets only its stream and a subsequent Yamux FIN allows a tail") {
        CHECK(run(context, run_pair(context, scenario::stalled)) == 0);
    }
}

TEST_CASE("tunnel-start: validate role, version and reverse flow after confirmation") {
    initialize_network();
    csio::io_context context{1};
    SUBCASE("wrong role") { CHECK(run(context, run_pair(context, scenario::role)) == 0); }
    SUBCASE("wrong version") { CHECK(run(context, run_pair(context, scenario::version)) == 0); }
    SUBCASE("reverse") { CHECK(run(context, run_pair(context, scenario::reverse)) == 0); }
}

TEST_CASE("tunnel-deadline: silent peer" * doctest::skip()) {
    initialize_network();
    csio::io_context context{1};
    CHECK(run(context, run_pair(context, scenario::startup_timeout)) == 0);
}

TEST_CASE("tunnel-deadline: TCP half-close" * doctest::skip()) {
    initialize_network();
    csio::io_context context{1};
    CHECK(run(context, run_pair(context, scenario::tcp_timeout)) == 0);
}
}
