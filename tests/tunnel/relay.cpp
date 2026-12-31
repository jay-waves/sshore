#include <doctest/doctest.h>
#include <sstream>
#include "ssh_client.hpp"
#include "tunnel_loop.hpp"
#include "tunnel_relay.hpp"
#include "tunnel_start.hpp"
#include "yamux_stream.hpp"
#include <boost/corosio/delay.hpp>
#include <boost/corosio/local_connect_pair.hpp>
#include <boost/corosio/local_stream_socket.hpp>
#include <boost/corosio/tcp_acceptor.hpp>
#include <memory>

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
    octet byte{};
    auto [ec, n] = co_await source.read_some(capy::mutable_buffer(&byte, 1));
    if (ec != capy::cond::eof || n) co_return {std::make_error_code(std::errc::protocol_error)};
    co_return {error_code{}};
}

task<results<>> send_tail(auto &dest) {
    // Cross two relay buffer boundaries after receiving FIN.
    vec<octet> data(131089, octet{0x5a});
    auto [ec, n] = co_await capy::write(dest, capy::const_buffer(data.data(), data.size()));
    if (ec) co_return {ec};
    if (n != data.size()) co_return {std::make_error_code(std::errc::io_error)};
    co_return {error_code{}};
}

task<results<>> receive_tail(auto &source) {
    vec<octet> data(131089);
    auto [ec, n] = co_await capy::read(source, capy::mutable_buffer(data.data(), data.size()));
    if (ec) co_return {ec};
    if (n != data.size() || data != vec<octet>(data.size(), octet{0x5a}))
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

task<results<>> drop_without_credit(mux &client, mux &server) {
    auto stream = client.open_stream();
    auto [ec, remote] = co_await server.accept_stream();
    if (ec) co_return {ec};
    vec<octet> window(yamux::default_window_size);
    auto [sent, n] = co_await capy::write(stream, capy::const_buffer(window.data(), window.size()));
    if (sent) co_return {sent};
    CHECK(n == window.size());
    // Don't read until the lossy write returns. Even its length prefix must be dropped.
    auto [error] = co_await stream.write_datagram({}, steady_clock::now() + 30s);
    if (error) co_return {error};
    stream.close_write();
    auto [read, count] = co_await capy::read(remote, capy::mutable_buffer(window.data(), window.size()));
    if (read) co_return {read};
    CHECK(count == window.size());
    co_return co_await expect_eof(remote);
}

enum class scenario { fin, stalled, lossy, role, version, reverse, rejected, changed_slot, startup_timeout, tcp_timeout };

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
    if (test == scenario::changed_slot) request.slot = 23;
    bool ready = false;
    auto capture = [&]() -> task<results<>> {
        auto [ec] = co_await receiver.begin(server, tunnel_role::capture, received);
        if (ec) co_return {ec};
        CHECK(received.resource == request.resource);
        CHECK(received.profile == 1);
        CHECK(received.slot == (test == scenario::changed_slot ? 23 : 0));
        ready = true;
        if (test == scenario::rejected) {
            server.reset(1);
            co_return {error_code{}};
        }
        co_return co_await receiver.confirm(42, nullptr);
    };
    auto [ec, sent, accepted] = co_await capy::when_all(
        initiator.begin(client, tunnel_role::forward, request), capture());
    CHECK(ready);
    if (test == scenario::rejected || test == scenario::changed_slot) {
        CHECK(request.slot == (test == scenario::changed_slot ? 23 : 0));
        if (test == scenario::rejected)
            co_return {ec == capy::cond::eof ? error_code{} : invalid};
        co_return {ec == invalid ? error_code{} : invalid};
    }
    if (ec) co_return {ec};
    CHECK(request.slot == 42);
    bool announced = false;
    for (int attempt = 0; attempt < 2; ++attempt) {
        auto [error] = co_await initiator.confirm(request.slot, &announced);
        if (error) co_return {error};
        CHECK(announced);
    }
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
        if (test == scenario::lossy) co_return co_await drop_without_credit(client, server);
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

TEST_CASE("tunnel-loop: cancel and join children after either session branch exits") {
    initialize_network();
    csio::io_context context{1};
    pair_of_sockets transport(context), idle(context);
    bool disconnect = false;
    SUBCASE("peer EOF") { disconnect = true; }
    SUBCASE("local failure") {}

    bool read_canceled{}, timer_canceled{};
    capy::async_event waiting;
    auto reader = [&]() -> task<results<>> {
        octet byte{};
        auto [ec, n] = co_await idle.local.read_some(capy::mutable_buffer(&byte, 1));
        read_canceled = ec == capy::cond::canceled;
        co_return {ec};
    };
    auto timer = [&]() -> task<results<>> {
        waiting.set();
        auto [ec] = co_await csio::delay(10s);
        timer_canceled = ec == capy::cond::canceled;
        co_return {ec};
    };
    auto serve = [&](mux &, tunnel_flows &flows) -> task<results<>> {
        flows.launch("idle socket")(reader());
        flows.launch("idle timer")(timer());
        (void)co_await waiting.wait();
        if (!disconnect) co_return {std::make_error_code(std::errc::address_in_use)};
        transport.peer.close();
        co_return co_await csio::delay(10s);
    };
    auto start = steady_clock::now();
    CHECK(run_tunnel_loop(context, transport.local, yamux::role::client, serve) == (disconnect ? 0 : 1));
    CHECK(steady_clock::now() - start < 2s);
    CHECK(read_canceled);
    CHECK(timer_canceled);
}

TEST_CASE("tunnel-loop: flow errors are isolated and join includes frame destruction") {
    csio::io_context context{1};
    pair_of_sockets transport(context);
    mux client(transport.local, yamux::role::client);
    tunnel_flows flows(context);
    capy::async_event started;
    bool canceled{};
    auto broken = []() -> task<results<>> {
        throw std::runtime_error("flow failure");
        co_return {error_code{}};
    };
    auto sibling = [&](std::shared_ptr<int> lifetime) -> task<results<>> {
        // No peer acknowledges this stream. A write must wait for credit.
        auto stream = client.open_stream();
        started.set();
        auto [ec, n] = co_await stream.write_some(capy::const_buffer(lifetime.get(), sizeof(int)));
        canceled = ec == capy::cond::canceled && !n;
        co_return {ec};
    };
    auto session = [&]() -> task<results<>> {
        auto failed_launch = []() -> task<results<>> { throw std::runtime_error("launch failed"); };
        CHECK_THROWS_AS(flows.launch("failed launch")(failed_launch()), std::runtime_error);
        flows.launch("broken flow")(broken());
        auto owner = std::make_shared<int>(1);
        std::weak_ptr<int> frame = owner;
        flows.launch("sibling")(sibling(std::move(owner)));
        (void)co_await started.wait();
        CHECK_FALSE(frame.expired());
        auto [ec] = co_await flows.stop_and_join();
        CHECK(canceled);
        CHECK(frame.expired());
        co_return {ec};
    };
    CHECK(run(context, session()) == 0);
}

TEST_CASE("tunnel-relay: a lossy datagram never waits for stream credit") {
    initialize_network();
    csio::io_context context{1};
    CHECK(run(context, run_pair(context, scenario::lossy)) == 0);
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
    SUBCASE("capture resets setup before confirmation") {
        CHECK(run(context, run_pair(context, scenario::rejected)) == 0);
    }
    SUBCASE("reconnect cannot replace a pinned slot") {
        CHECK(run(context, run_pair(context, scenario::changed_slot)) == 0);
    }
    SUBCASE("reverse announces the confirmed address only once") {
        struct capture_stdout {
            std::ostringstream output;
            std::streambuf *previous = std::cout.rdbuf(output.rdbuf());
            ~capture_stdout() { std::cout.rdbuf(previous); }
        } capture;
        CHECK(run(context, run_pair(context, scenario::reverse)) == 0);
        CHECK(capture.output.str() == "READY 127.9.0.42\n");
    }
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
