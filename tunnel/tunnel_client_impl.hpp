#pragma once
#include "tunnel_client.hpp"
#include "byte_order.hpp"

#include "ssh_channel_stream.hpp"
#include "stdio_stream.hpp"
#include "capture_backend.hpp"
#include "tunnel_relay.hpp"
#include "yamux_stream.hpp"
#include "tunnel_start.hpp"

#include <boost/capy/ex/async_event.hpp>
#include <boost/capy/ex/run_async.hpp>
#include <boost/capy/ex/this_coro.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/when_all.hpp>
#include <boost/capy/when_any.hpp>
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
#include <exception>
#include <map>
#include <memory>
#include <type_traits>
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

struct udp_flow_table final {
    std::map<flow_key, arc<udp_association>> entries;
};

struct udp_flow_lease final {
    arc<udp_flow_table> flows;
    arc<capture_type> capture;
    flow_key key;
    arc<udp_association> association;

    ~udp_flow_lease() {
        auto it = flows->entries.find(key);
        if (it != flows->entries.end() && it->second == association)
            flows->entries.erase(it);
        release_route(*capture, association->route);
    }
};

task<results<>> write_udp_packets(auto &stream,
                                  const arc<udp_association> &association) {
    for (;;) {
        association->expire(steady_clock::now());
        if (association->pending.empty()) {
            association->readable.clear();
            auto [error] = co_await association->readable.wait();
            if (error)
                co_return {error};
            continue;
        }
        auto packet = std::move(association->pending.front());
        association->pending.pop_front();
        SSHO_PROBE(begin, udp_relay, 0, stream.id(), packet.bytes.size());
        auto [error] = co_await stream.write_datagram(
            std::as_bytes(std::span(packet.bytes)), packet.expires);
        if (error)
            co_return {error};
        SSHO_PROBE(end, udp_relay, 0, stream.id(), packet.bytes.size());
    }
}

task<results<>> read_udp_replies(auto &stream,
                                 const arc<capture_type> &capture,
                                 const arc<udp_association> &association) {
    // WinDivert prepends IP and UDP headers in place before synchronous injection.
    vec<u8> packet(reply_header_size + max_udp_payload);
    auto payload = std::span(packet).subspan(reply_header_size);
    for (;;) {
        auto [frame_error, size] = co_await read_udp_frame(stream, payload);
        if (frame_error)
            co_return {frame_error};
        association->active = steady_clock::now();
        SSHO_PROBE(begin, udp_relay, 1, stream.id(), size);
        if (auto error = send_reply(*capture, association->route, {packet.data(), reply_header_size + size}))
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

task<results<>> run_udp_association(auto multiplexer,
                                    arc<capture_type> capture,
                                    arc<udp_flow_table> flows, flow_key key,
                                    arc<udp_association> association) {
    udp_flow_lease lease{flows, capture, key, association};
    auto stream = multiplexer->open_stream();
    auto [open_error] = co_await csio::timeout(open_flow(stream, 'u', udp_port(key)),
                                                std::chrono::seconds(30));
    if (open_error) {
        if (stream.id())
            stream.reset();
        co_return {open_error};
    }
    // Idle expiry and either I/O failure stop the entire association.
    (void)co_await capy::when_all(write_udp_packets(stream, association),
                                 read_udp_replies(stream, capture, association),
                                 association->wait_idle());
    stream.reset();
    co_return {error_code{}};
}

task<results<>> relay_local_socket(auto multiplexer,
                                   csio::tcp_socket local, uint16_t target_port,
                                   arc<capture_type> divert,
                                   uint16_t reflected_port) {
    // Release the claim even if the remote refuses the port or the handshake times out.
    struct claim_guard {
        capture_type *capture;
        uint16_t port;
        ~claim_guard() {
            if (capture && port)
                finish_claim(*capture, port);
        }
    } claim{divert.get(), reflected_port};
    auto stream = multiplexer->open_stream();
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

task<results<>> accept_local_sockets(csio::io_context &context,
                                     auto multiplexer,
                                     tunnel_client_config config) {
    tunnel_start<typename decltype(multiplexer)::element_type> startup;
    auto [start_error] = co_await startup.begin(*multiplexer, tunnel_role::capture, config.setup);
    if (start_error)
        co_return {start_error};
    csio::tcp_acceptor acceptor(context);
    arc<capture_type> capture;
    listener backend;
    if (auto error = backend.open(acceptor, config, capture))
        co_return {error};
    auto [ready_error] = co_await startup.confirm(config.setup.slot, config.announced);
    if (ready_error)
        co_return {ready_error};
    spdlog::info("Yamux tunnel listening on 127.0.0.1:{}", acceptor.local_endpoint().port());
    auto executor = co_await capy::this_coro::executor;
    auto accept_tcp = [&]() -> task<results<>> {
        for (;;) {
            auto [error, local] = co_await acceptor.accept();
            if (error)
                co_return {error};
            const auto reflected_port = local.remote_endpoint().port();
            const auto destination_port = capture->claim(reflected_port);
            if (!destination_port) {
                local.close();
                continue;
            }
            capy::run_async(
                executor,
                [](auto result) noexcept {
                    using Result = std::decay_t<decltype(result)>;
                    if constexpr (std::is_same_v<Result, std::exception_ptr>) {
                        if (result)
                            spdlog::error("local tunnel flow raised an exception");
                    } else if (std::get<0>(result) && std::get<0>(result) != capy::error::canceled) {
                        spdlog::debug("local tunnel flow ended: {}", std::get<0>(result).message());
                    }
                })(relay_local_socket(multiplexer, std::move(local), destination_port, capture,
                                      reflected_port));
        }
    };
    if (!needs_pump(config.setup.mask()))
        co_return co_await accept_tcp();

    auto udp_flows = std::make_shared<udp_flow_table>();
    auto deliver = [&](udp_packet packet) {
        const flow_key key = udp_key(packet);
        auto &entries = udp_flows->entries;
        if (auto it = entries.find(key); it != entries.end()) {
            it->second->push(std::move(packet.payload));
            return;
        }
        if (entries.size() >= 4096) {
            SSHO_PROBE(sample, udp_drop, 3, 0, packet.payload.size());
            return;
        }
        auto association = std::make_shared<udp_association>();
        association->route = udp_route_for(packet);
        association->low_latency = config.setup.quic();
        association->push(std::move(packet.payload));
        entries.emplace(key, association);
        capy::run_async(executor, [](auto result) noexcept {
            using Result = std::decay_t<decltype(result)>;
            if constexpr (std::is_same_v<Result, std::exception_ptr>) {
                if (result)
                    spdlog::error("UDP tunnel association raised an exception");
            } else if (std::get<0>(result)) {
                spdlog::debug("UDP tunnel association ended: {}",
                              std::get<0>(result).message());
            }
        })(run_udp_association(multiplexer, capture, udp_flows, key, association));
    };
    auto [error, tcp, packets] = co_await capy::when_all(
        accept_tcp(), receive_packets(context, *capture, deliver));
    co_return {error};
}

} // namespace

// A failed bind or capture setup must also stop the transport reader.
static task<results<>> serve_local(csio::io_context &context, auto mux,
                                   const tunnel_client_config &config) {
    try {
        auto [error] = co_await accept_local_sockets(context, mux, config);
        if (error && error != capy::cond::canceled)
            mux->shutdown(error);
    } catch (const std::exception &e) {
        spdlog::error("Tunnel startup failed: {}", e.what());
        mux->shutdown(std::make_error_code(std::errc::io_error));
    }
    co_return {error_code{}};
}

template <class Transport>
task<results<>> run_tunnel_client(csio::io_context &context, Transport &transport,
                                  tunnel_client_config config) {
    auto multiplexer = std::make_shared<yamux::multiplexer<Transport>>(
        transport, config.setup.profile ? yamux::role::client : yamux::role::server);
    auto outcome = co_await capy::when_any(multiplexer->run(),
                                           serve_local(context, multiplexer, config));
    (void)outcome;
    auto error = multiplexer->failure();
    if (error == capy::error::eof)
        error.clear();
    multiplexer->shutdown();
    co_return {error};
}

} // namespace ssho
