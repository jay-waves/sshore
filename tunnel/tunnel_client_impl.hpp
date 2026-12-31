#pragma once
#include "tunnel_client.hpp"
#include "byte_order.hpp"

#include "ssh_channel_stream.hpp"
#include "stdio_stream.hpp"
#include "capture_backend.hpp"
#include "tunnel_relay.hpp"
#include "tunnel_loop.hpp"
#include "tunnel_start.hpp"

#include <boost/capy/ex/async_event.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/when_all.hpp>
#include <boost/corosio/delay.hpp>
#include <boost/corosio/endpoint.hpp>
#include <boost/corosio/timeout.hpp>
#include <boost/corosio/ipv4_address.hpp>
#include <boost/corosio/tcp_acceptor.hpp>
#include <boost/corosio/tcp_socket.hpp>
#include <spdlog/spdlog.h>

#include <array>
#include <chrono>
#include <cstdint>
#include <deque>
#include <map>
#include <utility>

namespace ssho {
namespace {

using namespace capture;

struct udp_association final {
    udp_route route{};
    struct datagram {
        vec<uint8_t> bytes;
        steady_clock::time_point expires;
    };
    std::deque<datagram> pending;
    bool low_latency = false;
    capy::async_event readable;
    bool closed = false;
    steady_clock::time_point active = steady_clock::now();

    task<results<>> wait_idle() {
        for (;;) {
            const auto deadline = active + std::chrono::minutes(1);
            if (steady_clock::now() >= deadline) {
                closed = true;
                co_return {std::make_error_code(std::errc::timed_out)};
            }
            auto [error] = co_await csio::delay(deadline);
            if (error)
                co_return {error};
        }
    }

    // Only this connection executor touches the queue and flow table.
    void expire(steady_clock::time_point now) {
        if (low_latency)
            while (!pending.empty() && pending.front().expires <= now) {
                SSHO_PROBE(sample, udp_drop, 0, 0, pending.front().bytes.size());
                pending.pop_front();
            }
    }

    void push(vec<uint8_t> packet) {
        if (closed)
            return;
        const auto now = steady_clock::now();
        expire(now);
        if (low_latency && pending.size() >= 16) {
            SSHO_PROBE(sample, udp_drop, 1, 0, pending.front().bytes.size());
            pending.pop_front();
        } else if (pending.size() >= 128) {
            SSHO_PROBE(sample, udp_drop, 2, 0, packet.size());
            return;
        }
        active = now;
        const auto expires = low_latency ? now + quic_queue_limit : steady_clock::time_point::max();
        pending.push_back({std::move(packet), expires});
        SSHO_PROBE(sample, udp_queue, 0, 0, pending.size());
        readable.set();
    }
};

// The session outlives all child tasks. Map nodes stay stable until their
// association has joined both pumps and the idle timer.
struct capture_session {
    listener backend;
    opt<capture_type> capture;
    using udp_table = std::map<flow_key, udp_association>;
    udp_table udp;
};

task<results<>> write_udp_packets(auto &stream, udp_association &association) {
    for (;;) {
        association.expire(steady_clock::now());
        if (association.pending.empty()) {
            association.readable.clear();
            auto [error] = co_await association.readable.wait();
            if (error)
                co_return {error};
            continue;
        }
        auto packet = std::move(association.pending.front());
        association.pending.pop_front();
        SSHO_PROBE(begin, udp_relay, 0, stream.id(), packet.bytes.size());
        auto [error] = co_await stream.write_datagram(
            std::as_bytes(std::span(packet.bytes)), packet.expires);
        if (error)
            co_return {error};
        SSHO_PROBE(end, udp_relay, 0, stream.id(), packet.bytes.size());
    }
}

task<results<>> read_udp_replies(auto &stream, capture_type &capture, udp_association &association) {
    // WinDivert prepends IP and UDP headers in place before synchronous injection.
    vec<u8> packet(reply_header_size + max_udp_payload);
    auto payload = std::span(packet).subspan(reply_header_size);
    for (;;) {
        auto [frame_error, size] = co_await read_udp_frame(stream, payload);
        if (frame_error)
            co_return {frame_error};
        association.active = steady_clock::now();
        SSHO_PROBE(begin, udp_relay, 1, stream.id(), size);
        if (auto error = send_reply(capture, association.route, {packet.data(), reply_header_size + size}))
            co_return {error};
        SSHO_PROBE(end, udp_relay, 1, stream.id(), size);
    }
}

task<results<>> open_flow(auto &stream, uint8_t kind, uint16_t port) {
    if (!stream.id())
        co_return {std::make_error_code(std::errc::connection_aborted)};
    arr<uint8_t, 3> request{kind};
    store_uint(request.data() + 1, port);
    auto [error, written] = co_await capy::write(stream, capy::const_buffer(request.data(), request.size()));
    if (error || written != request.size())
        co_return {error ? error : std::make_error_code(std::errc::io_error)};
    uint8_t status = 1;
    auto [reply_error, count] = co_await capy::read(stream, capy::mutable_buffer(&status, 1));
    if (reply_error || count != 1 || status)
        co_return {reply_error ? reply_error : std::make_error_code(std::errc::connection_refused)};
    co_return {error_code{}};
}

task<results<>> run_udp_association(auto &mux, capture_session &session,
                                    capture_session::udp_table::iterator entry) {
    struct route_lease {
        capture_session &session;
        capture_session::udp_table::iterator entry;
        ~route_lease() {
            release_route(*session.capture, entry->second.route);
            session.udp.erase(entry);
        }
    } lease{session, entry};
    auto &[key, association] = *entry;
    auto stream = mux.open_stream();
    auto [open_error] = co_await csio::timeout(open_flow(stream, 'u', udp_port(key)),
                                                std::chrono::seconds(30));
    if (open_error) {
        if (stream.id())
            stream.reset();
        co_return {open_error};
    }
    // Idle expiry and either I/O failure stop the entire association.
    (void)co_await capy::when_all(write_udp_packets(stream, association),
                                 read_udp_replies(stream, *session.capture, association),
                                 association.wait_idle());
    stream.reset();
    co_return {error_code{}};
}

task<results<>> relay_local_socket(auto &mux,
                                   csio::tcp_socket local, uint16_t target_port,
                                   capture_type &divert,
                                   uint16_t reflected_port) {
    // Release the claim even if the remote refuses the port or the handshake times out.
    struct claim_guard {
        capture_type &capture;
        uint16_t port;
        ~claim_guard() {
            if (port) finish_claim(capture, port);
        }
    } claim{divert, reflected_port};
    auto stream = mux.open_stream();
    auto [open_error] = co_await csio::timeout(open_flow(stream, 't', target_port),
                                                std::chrono::seconds(30));
    if (open_error) {
        if (stream.id())
            stream.reset();
        local.close();
        co_return {open_error};
    }
    auto [error] = co_await relay(local, stream);
    local.close();
    co_return {error};
}

template<class Mux>
task<results<>> accept_local_sockets(csio::io_context &context, Mux &mux, tunnel_flows &flows,
                                     capture_session &session, tunnel_client_config &config) {
    tunnel_start<Mux> startup;
    auto [start_error] = co_await startup.begin(mux, tunnel_role::capture, config.setup);
    if (start_error) co_return {start_error};
    csio::tcp_acceptor acceptor(context);
    if (auto error = session.backend.open(acceptor, config, session.capture))
        co_return {error};
    auto &capture = *session.capture;
    auto [ready_error] = co_await startup.confirm(config.setup.slot, config.announced);
    if (ready_error)
        co_return {ready_error};
    spdlog::info("Yamux tunnel listening on 127.0.0.1:{}", acceptor.local_endpoint().port());
    auto accept_tcp = [&]() -> task<results<>> {
        for (;;) {
            auto [error, local] = co_await acceptor.accept();
            if (error)
                co_return {error};
            const auto reflected_port = local.remote_endpoint().port();
            const auto destination_port = capture.claim(reflected_port);
            if (!destination_port) {
                local.close();
                continue;
            }
            flows.launch("local tunnel flow")(
                relay_local_socket(mux, std::move(local), destination_port, capture, reflected_port));
        }
    };
    if (!needs_pump(config.setup.mask()))
        co_return co_await accept_tcp();

    auto deliver = [&](udp_packet packet) {
        const flow_key key = udp_key(packet);
        auto &entries = session.udp;
        if (auto it = entries.find(key); it != entries.end()) {
            it->second.push(std::move(packet.payload));
            return;
        }
        if (entries.size() >= 4096) {
            SSHO_PROBE(sample, udp_drop, 3, 0, packet.payload.size());
            return;
        }
        auto entry = entries.try_emplace(key).first;
        auto &association = entry->second;
        association.route = udp_route_for(packet);
        association.low_latency = config.setup.quic();
        association.push(std::move(packet.payload));
        flows.launch("UDP tunnel association")(run_udp_association(mux, session, entry));
    };
    auto [error, tcp, packets] = co_await capy::when_all(
        accept_tcp(), receive_packets(context, capture, deliver));
    co_return {error};
}

} // namespace

template <class Transport>
int run_tunnel_client(csio::io_context &context, Transport &transport, tunnel_client_config config) {
    auto role = config.setup.profile ? yamux::role::client : yamux::role::server;
    capture_session session;
    return run_tunnel_loop(context, transport, role, [&](auto &mux, tunnel_flows &flows) {
        return accept_local_sockets(context, mux, flows, session, config);
    });
}

} // namespace ssho
