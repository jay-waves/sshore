#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "ssh_client.hpp"
#include "ssh_channel_stream.hpp"
#include "tunnel_relay.hpp"
#include "yamux_stream.hpp"
#include <boost/corosio/tcp_acceptor.hpp>
#include <boost/corosio/delay.hpp>
#include <boost/corosio/native/native_socket_option.hpp>
#include <boost/corosio/wait_type.hpp>
#include <wolfssh/ssh.h>
#include <wolfssl/certs_test.h>
#include <wolfssl/wolfcrypt/wc_mldsa.h>
#include <algorithm>
#include <charconv>
#include <iostream>
#include <span>

namespace {
using namespace ssho;
using namespace std::chrono_literals;
using mux = yamux::multiplexer<ssh_channel_stream>;

struct endpoint {
    box<WOLFSSH_CTX, decltype(&wolfSSH_CTX_free)> ctx;
    box<WOLFSSH, decltype(&wolfSSH_free)> session{nullptr, wolfSSH_free};

    endpoint(csio::tcp_socket &socket, bool server, u32 window)
        : ctx(wolfSSH_CTX_new(server ? WOLFSSH_ENDPOINT_SERVER : WOLFSSH_ENDPOINT_CLIENT,
                              nullptr), wolfSSH_CTX_free) {
        if (!ctx || wolfSSH_CTX_SetWindowPacketSize(ctx.get(), window, ssh_packet_size))
            throw std::runtime_error("wolfSSH context");
        if (server) {
            if (wolfSSH_CTX_UsePrivateKey_buffer(ctx.get(), mldsa65_priv_only,
                                                sizeof(mldsa65_priv_only), WOLFSSH_FORMAT_ASN1))
                throw std::runtime_error("wolfSSH test host key");
            wolfSSH_SetUserAuth(ctx.get(), [](byte type, WS_UserAuthData *, void *) -> int {
                return type == WOLFSSH_USERAUTH_PASSWORD ? WOLFSSH_USERAUTH_SUCCESS
                                                         : WOLFSSH_USERAUTH_FAILURE;
            });
        } else {
            wolfSSH_CTX_SetPublicKeyCheck(ctx.get(), [](const byte *key, word32 size, void *) {
                // The SSH key blob and the test SPKI end with the same raw public key.
                auto expected = std::span(mldsa65_pub_spki).last(WC_MLDSA_65_PUB_KEY_SIZE);
                return std::ranges::ends_with(std::span(key, size), expected) ? 0 : -1;
            });
            wolfSSH_SetUserAuth(ctx.get(), [](byte type, WS_UserAuthData *data, void *) -> int {
                if (type != WOLFSSH_USERAUTH_PASSWORD) return WOLFSSH_USERAUTH_FAILURE;
                static constexpr byte password[] = "bench";
                data->sf.password.password = password;
                data->sf.password.passwordSz = sizeof(password) - 1;
                return WOLFSSH_USERAUTH_SUCCESS;
            });
        }
        session.reset(wolfSSH_new(ctx.get()));
        auto ssh = session.get();
        if (!ssh || !configure_ssh_session(ssh, socket) ||
            (!server && wolfSSH_SetUsername(ssh, "bench")))
            throw std::runtime_error("wolfSSH session");
    }
};

task<results<>> handshake(csio::tcp_socket &socket, WOLFSSH *ssh, int (*step)(WOLFSSH *)) {
    while (step(ssh) != WS_SUCCESS) {
        auto err = wolfSSH_get_error(ssh);
        if (err != WS_WANT_READ && err != WS_WANT_WRITE) {
            std::cerr << wolfSSH_get_error_name(ssh) << " (" << err << ")\n";
            co_return {std::make_error_code(std::errc::protocol_error)};
        }
        auto mode = err == WS_WANT_READ ? csio::wait_type::read : csio::wait_type::write;
        auto [ec] = co_await socket.wait(mode);
        if (ec) co_return {ec};
    }
    co_return {error_code{}};
}

struct link_pair {
    csio::tcp_socket left, right;

    explicit link_pair(csio::io_context &ctx) : left(ctx), right(ctx) {}

    task<results<>> connect(csio::io_context &ctx) {
        csio::tcp_acceptor listener(ctx);
        if (auto ec = listener.open()) co_return {ec};
        if (auto ec = listener.bind({csio::ipv4_address::loopback(), 0})) co_return {ec};
        if (auto ec = listener.listen()) co_return {ec};
        auto [connected] = co_await left.connect(listener.local_endpoint());
        if (connected) co_return {connected};
        auto [accepted, socket] = co_await listener.accept();
        if (accepted) co_return {accepted};
        right = std::move(socket);
        for (auto *s : {&left, &right})
            if (auto ec = s->set_option(csio::native_socket_option::no_delay{true})) co_return {ec};
        co_return {error_code{}};
    }
};

struct workload {
    str_view name;
    usize size;
    usize write_size = size;
    bool bulk() const { return name.starts_with("bulk/"); }
};

constexpr workload cases[] = {
    {"tcp/64", 64}, {"tcp/1200", 1200}, {"tcp/65507", 65507},
    {"udp/64", 64}, {"udp/1200", 1200}, {"udp/65507", 65507},
    {"quic/64", 64}, {"quic/1200", 1200}, {"quic/65507", 65507},
    {"bulk/backpressure", 1 << 20}, {"bulk/upload", 1 << 20}, {"bulk/download", 1 << 20},
    {"bulk/upload-64k", 1 << 20, 64 << 10}, {"bulk/download-64k", 1 << 20, 64 << 10}
};

task<results<usize>> send_payload(csio::tcp_socket &socket, std::span<const u8> payload,
                                  usize write_size) {
    usize sent = 0;
    while (sent < payload.size()) {
        const auto size = std::min(write_size, payload.size() - sent);
        auto [error, n] = co_await capy::write(socket, capy::const_buffer(payload.data() + sent, size));
        sent += n;
        if (error || n != size) co_return {error, sent};
    }
    co_return {error_code{}, sent};
}

task<results<>> transfer(csio::tcp_socket &from, csio::tcp_socket &to,
                         const vec<u8> &payload, vec<u8> &buf, usize write_size) {
    auto [ec, sent, received] = co_await capy::when_all(
        send_payload(from, payload, write_size),
        capy::read(to, capy::mutable_buffer(buf.data(), buf.size())));
    if (!ec && (sent != payload.size() || received != buf.size()))
        co_return {std::make_error_code(std::errc::io_error)};
    co_return {ec};
}

task<results<>> datagram(mux::stream &from, mux::stream &to, const vec<u8> &payload,
                         vec<u8> &buf, bool quic) {
    auto expires = quic ? steady_clock::now() + quic_queue_limit : yamux::deadline::max();
    auto [ec] = co_await from.write_datagram(std::as_bytes(std::span(payload)), expires);
    if (ec) co_return {ec};
    auto [error, size] = co_await read_udp_frame(to, buf);
    if (error) co_return {error};
    if (size != payload.size()) co_return {std::make_error_code(std::errc::message_size)};
    co_return {error_code{}};
}

template<class Send>
task<results<>> measure(workload test, ms duration, Send send) {
    vec<u8> payload(test.size), buf(test.size);
    for (usize i = 0; i < test.size; ++i) payload[i] = u8(i);
    vec<double> samples;
    steady_clock::time_point start;
    const bool download = test.name.starts_with("bulk/download");
    const usize legs = test.bulk() ? 1 : 2;
    for (u64 iteration = 0;; ++iteration) {
        auto before = steady_clock::now();
        for (usize leg = 0; leg < legs; ++leg) {
            store_uint(payload.data(), iteration * 2 + leg);
            auto [ec] = co_await send(payload, buf, download || leg == 1);
            if (ec) co_return {ec};
            if (buf != payload) co_return {std::make_error_code(std::errc::bad_message)};
        }
        const auto now = steady_clock::now();
        if (!iteration) {
            start = now;
            continue;
        }
        samples.push_back(std::chrono::duration<double, std::micro>(now - before).count());
        if (now - start >= duration) break;
    }
    const double seconds = std::chrono::duration<double>(steady_clock::now() - start).count();
    std::ranges::sort(samples);
    const auto n = samples.size();
    const auto rate = double(n) * test.size * legs / seconds / 1e6;
    std::cout << test.name << "  n=" << n << "  MB/s=" << rate;
    for (usize p : {50, 95, 99})
        std::cout << "  p" << p << "-us=" << samples[(n * p - 1) / 100];
    std::cout << std::endl;
    co_return {error_code{}};
}

task<results<>> tcp(csio::io_context &ctx, mux::stream &outgoing, mux::stream &incoming,
                     workload test, ms duration) {
    link_pair local(ctx), remote(ctx);
    auto [left] = co_await local.connect(ctx);
    if (left) co_return {left};
    auto [right] = co_await remote.connect(ctx);
    if (right) co_return {right};
    auto drive = [&]() -> task<results<>> {
        auto [ec] = co_await measure(test, duration, [&](const auto &src, auto &dst, bool reverse) {
            return reverse ? transfer(remote.right, local.left, src, dst, test.write_size)
                           : transfer(local.left, remote.right, src, dst, test.write_size);
        });
        if (ec) co_return {ec};
        if (auto err = local.left.shutdown(csio::shutdown_send)) co_return {err};
        co_return {remote.right.shutdown(csio::shutdown_send)};
    };
    auto [error, a, b, c] = co_await capy::when_all(
        relay(local.right, outgoing), relay(remote.left, incoming), drive());
    co_return {error};
}

task<results<>> exercise(csio::io_context &ctx, mux &client, mux &server,
                         workload test, ms duration) {
    auto outgoing = client.open_stream();
    auto [ec, incoming] = co_await server.accept_stream();
    if (ec) co_return {ec};
    if (test.bulk() || test.name.starts_with("tcp/"))
        co_return co_await tcp(ctx, outgoing, incoming, test, duration);

    const bool quic = test.name.starts_with("quic/");
    // Start on the accepting side. Its first packet follows the open ACK on the wire.
    co_return co_await measure(test, duration, [&](const auto &src, auto &dst, bool reverse) {
        return reverse ? datagram(outgoing, incoming, src, dst, quic)
                       : datagram(incoming, outgoing, src, dst, quic);
    });
}

// Exercise the adapter without Yamux or relay buffering hiding a stalled
// final packet. A timed-out operation must leave the channel reusable.
task<results<>> check_channel(ssh_channel_stream &a, ssh_channel_stream &b, WOLFSSH *ssh) {
    vec<u8> left(2 * 1024 * 1024 + 31), right(left.size());
    vec<u8> x(left.size()), y(right.size());
    for (usize i = 0; i < left.size(); ++i) {
        left[i] = static_cast<u8>(i);
        right[i] = static_cast<u8>(i >> 8);
    }
    auto [timeout, bytes] = co_await csio::timeout(a.read_some(capy::mutable_buffer(x.data(), 1)), 5ms);
    if (timeout != capy::cond::timeout || bytes || wolfSSH_TriggerKeyExchange(ssh) != WS_SUCCESS)
        co_return {std::make_error_code(std::errc::protocol_error)};
    auto [ec, w1, w2, r1, r2] = co_await capy::when_all(
        capy::write(a, capy::const_buffer(left.data(), left.size())),
        capy::write(b, capy::const_buffer(right.data(), right.size())),
        capy::read(a, capy::mutable_buffer(x.data(), x.size())),
        capy::read(b, capy::mutable_buffer(y.data(), y.size())));
    if (ec) co_return {ec};
    if (x != right || y != left || wolfSSH_RekeyPending(ssh) || wolfSSH_OutputPending(ssh))
        co_return {std::make_error_code(std::errc::bad_message)};
    // Stop servicing b. The write runs out of remote window and must
    // share the outstanding receive with the reader until explicit cancel.
    auto reader = [&]() -> task<results<>> {
        auto [error, n] = co_await a.read_some(capy::mutable_buffer(x.data(), 1));
        if (error != capy::cond::canceled || n)
            co_return {std::make_error_code(std::errc::protocol_error)};
        co_return {};
    };
    auto writer = [&]() -> task<results<>> {
        auto [error, n] = co_await capy::write(a, capy::const_buffer(left.data(), left.size()));
        if (error != capy::cond::canceled || n >= left.size())
            co_return {std::make_error_code(std::errc::protocol_error)};
        co_return {};
    };
    auto cancel = [&]() -> task<results<>> {
        auto [error] = co_await csio::delay(10ms);
        a.cancel();
        co_return {error};
    };
    auto [error, read, written, stopped] = co_await capy::when_all(reader(), writer(), cancel());
    co_return {error};
}

task<results<>> benchmark(csio::io_context &context, str_view filter, ms duration) {
    link_pair wire(context);
    auto [connected] = co_await wire.connect(context);
    if (connected) co_return {connected};
    const u32 window = filter == "channel/check" ? 4 * ssh_packet_size : WINDOW_SZ_UPPER_BOUND;
    endpoint client(wire.left, false, window), server(wire.right, true, window);
    auto [ec, a, b] = co_await capy::when_all(
        handshake(wire.left, client.session.get(), wolfSSH_connect),
        handshake(wire.right, server.session.get(), wolfSSH_accept));
    if (ec) co_return {ec};
    ssh_channel_stream local(wire.left, client.session.get());
    ssh_channel_stream peer(wire.right, server.session.get());
    if (filter == "channel/check" || filter == "bulk/backpressure") {
        for (auto *socket : {&wire.left, &wire.right})
            if (auto error = socket->set_option(csio::native_socket_option::send_buffer_size{32768}))
                co_return {error};
        if (filter == "channel/check") co_return co_await check_channel(local, peer, client.session.get());
    }
    mux tx(local, yamux::role::client), rx(peer, yamux::role::server);
    auto run = [&]() -> task<results<>> {
        error_code error;
        for (auto test : cases) {
            if (filter.empty() && test.name == "bulk/backpressure") continue;
            if (!filter.empty() && test.name != filter) continue;
            auto [result] = co_await exercise(context, tx, rx, test, duration);
            if (result) {
                std::cerr << test.name << ": ";
                error = result;
                break;
            }
        }
        tx.shutdown();
        rx.shutdown();
        co_return {error};
    };
    auto [error, x, y, z] = co_await capy::when_all(tx.run(), rx.run(), run());
    co_return {error};
}

task<results<>> checked(csio::io_context &context, str_view filter, ms duration) try {
    const auto limit = 15s + duration * (filter.empty() ? std::size(cases) : 1);
    auto [ec] = co_await csio::timeout(benchmark(context, filter, duration), limit);
    if (ec) std::cerr << ec.message() << '\n';
    co_return {ec};
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    co_return {std::make_error_code(std::errc::io_error)};
}
} // namespace

int main(int argc, char **argv) {
    using namespace ssho;
    str_view filter = argc > 1 ? argv[1] : "";
    u16 millis{};
    str_view value = argc == 3 ? argv[2] : "300";
    auto [end, ec] = std::from_chars(value.data(), value.data() + value.size(), millis);
    if (argc > 3 || ec != std::errc{} || end != value.data() + value.size() || !millis ||
        (!filter.empty() && filter != "channel/check" && !std::ranges::contains(cases, filter, &workload::name))) {
        std::cerr << "ssho-tunnel-bench [case [milliseconds]]\n  channel/check\n";
        for (auto test : cases) std::cerr << "  " << test.name << '\n';
        return 1;
    }
    ssho::initialize_network();
    if (wolfSSH_Init()) return 1;
    struct library { ~library() { wolfSSH_Cleanup(); } } library;
    ssho::csio::io_context context{1};
    return ssho::run(context, checked(context, filter, ms(millis)));
}
