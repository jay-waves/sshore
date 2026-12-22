#define NOMINMAX
#include "tunnel_client.hpp"
#include "byte_order.hpp"

#include "ssh_channel_stream.hpp"
#include "stdio_stream.hpp"
#ifdef _WIN32
#include "divert_tcp_windows.hpp"
#include "windows/vsock_stream.hpp"
#else
#include "ebpf_tunnel_linux.hpp"
#endif
#include "tunnel_relay.hpp"
#include "yamux_stream.hpp"
#include "tunnel_start.hpp"
#ifndef _WIN32
#include "tunnel_pool.hpp"
#endif

#include <boost/capy/ex/async_waker.hpp>
#include <boost/capy/ex/run_async.hpp>
#include <boost/capy/ex/this_coro.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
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
#include <mutex>
#include <thread>
#include <type_traits>
#include <utility>
#ifndef _WIN32
#include <netinet/in.h>
#include <unistd.h>
#endif

namespace ssho {
namespace {

#ifdef _WIN32
using capture_type = divert_tcp;
using flow_key = tuple;
using udp_route = datagram;
using udp_packet = divert_tcp::udp_packet;

uint16_t udp_port(const flow_key &key) {
    return key.dport;
}
flow_key udp_key(const udp_packet &packet) {
    return packet.route.tuple;
}
udp_route udp_route_for(const udp_packet &packet) {
    return packet.route;
}
#else
using capture_type = ebpf_tunnel;
using flow_key = ssho_udp_key;
using udp_route = ssho_udp_key;
using udp_packet = ebpf_udp_datagram;

uint16_t udp_port(const flow_key &key) {
    return key.binding.port;
}
flow_key udp_key(const udp_packet &packet) {
    return packet.route;
}
udp_route udp_route_for(const udp_packet &packet) {
    return packet.route;
}
#endif

struct udp_association final {
    udp_route route{};
    std::mutex mutex;
    using clock = std::chrono::steady_clock;
    struct datagram {
        vec<uint8_t> bytes;
        clock::time_point expires;
    };
    std::deque<datagram> pending;
    bool low_latency = false;
    capy::async_waker readable;
    bool closed = false;
    clock::time_point active = clock::now();

    task<results<>> wait_idle() {
        for (;;) {
            clock::time_point deadline;
            {
                std::lock_guard lock(mutex);
                deadline = active + std::chrono::minutes(1);
                if (clock::now() >= deadline) {
                    closed = true;
                    co_return {error_code{}};
                }
            }
            auto [error] = co_await csio::delay(deadline);
            if (error)
                co_return {error};
        }
    }

    // Called with the queue locked, before admission and before framing.
    void expire(clock::time_point now) {
        if (low_latency)
            while (!pending.empty() && pending.front().expires <= now)
                pending.pop_front();
    }

    bool push(vec<uint8_t> packet) {
        std::lock_guard lock(mutex);
        if (closed)
            return false;
        const auto now = clock::now();
        expire(now);
        if (pending.size() >= (low_latency ? 16u : 128u))
            return false;
        active = now;
        pending.push_back({std::move(packet), low_latency ? active + std::chrono::milliseconds(10)
                                                        : clock::time_point::max()});
        readable.wake();
        return true;
    }
};

struct udp_flow_table final {
    std::mutex mutex;
    std::map<flow_key, std::shared_ptr<udp_association>> entries;
};

struct udp_flow_lease final {
    std::shared_ptr<udp_flow_table> flows;
    std::shared_ptr<capture_type> capture;
    flow_key key;
    std::shared_ptr<udp_association> association;

    ~udp_flow_lease() {
        {
            std::lock_guard lock(association->mutex);
            association->closed = true;
        }
        association->readable.wake();
        std::lock_guard lock(flows->mutex);
        auto it = flows->entries.find(key);
        if (it != flows->entries.end() && it->second == association)
            flows->entries.erase(it);
#ifndef _WIN32
        capture->release_udp(association->route);
#endif
    }
};

task<results<>> write_udp_packets(auto &stream,
                                  const std::shared_ptr<udp_association> &association) {
    for (;;) {
        udp_association::datagram packet;
        bool found = false;
        {
            std::lock_guard lock(association->mutex);
            // Drop stale QUIC packets only before writing the two-byte frame header.
            association->expire(udp_association::clock::now());
            if (!association->pending.empty()) {
                packet = std::move(association->pending.front());
                association->pending.pop_front();
                found = true;
            } else if (association->closed) {
                co_return {std::make_error_code(std::errc::operation_canceled)};
            }
        }
        if (!found) {
            auto [error] = co_await association->readable.wait();
            if (error)
                co_return {error};
            continue;
        }
        auto [error] = co_await stream.write_datagram(
            std::as_bytes(std::span(packet.bytes)), packet.expires);
        if (error)
            co_return {error};
    }
}

task<results<>> read_udp_replies(auto &stream,
                                 const std::shared_ptr<capture_type> &capture,
                                 const std::shared_ptr<udp_association> &association) {
    arr<uint8_t, 2> header{};
    vec<uint8_t> packet(65507);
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
        {
            std::lock_guard lock(association->mutex);
            association->active = udp_association::clock::now();
        }
#ifdef _WIN32
        udp_packet route{association->route, {}};
        const DWORD error = capture->send_udp(association->route.tuple.dport % 4, route,
                                              std::span<const uint8_t>(packet.data(), size));
        if (error != ERROR_SUCCESS)
            co_return {error_code(static_cast<int>(error), std::system_category())};
#else
        auto error =
            capture->send_udp(association->route, std::span<const uint8_t>(packet.data(), size));
        if (error)
            co_return {error};
#endif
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
                                    std::shared_ptr<capture_type> capture,
                                    std::shared_ptr<udp_flow_table> flows, flow_key key,
                                    std::shared_ptr<udp_association> association) {
    udp_flow_lease lease{flows, capture, key, association};
    auto stream = multiplexer->open_stream();
    auto [open_error] = co_await csio::timeout(open_flow(stream, 'u', udp_port(key)),
                                                std::chrono::seconds(30));
    if (open_error) {
        if (stream.id())
            stream.reset();
        co_return {open_error};
    }
    auto outcome = co_await capy::when_any(udp_pump(write_udp_packets(stream, association)),
                                           udp_pump(read_udp_replies(stream, capture, association)),
                                           association->wait_idle());
    (void)outcome;
    stream.reset();
    co_return {error_code{}};
}

task<results<>> relay_local_socket(auto multiplexer,
                                   csio::tcp_socket local, uint16_t target_port,
                                   std::shared_ptr<capture_type> divert = {},
                                   uint16_t reflected_port = 0) {
#ifdef _WIN32
    // Release the claim even if the remote refuses the port or the handshake times out.
    struct claim_guard {
        capture_type *capture;
        uint16_t port;
        ~claim_guard() {
            if (capture && port)
                capture->finish(port);
        }
    } claim{divert.get(), reflected_port};
#endif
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
    auto executor = co_await capy::this_coro::executor;
    auto start_flow = [&](csio::tcp_socket local, u16 port,
                          std::shared_ptr<capture_type> capture = {}, u16 reflected = 0) {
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
            })(relay_local_socket(multiplexer, std::move(local), port, std::move(capture), reflected));
    };
#ifdef _WIN32
    if (config.daemon_flows) {
        // Each request names a one-shot Windows loopback listener. The guest
        // destination stays fixed for the lifetime of this Yamux connection.
        stdio_stream requests;
        for (;;) {
            arr<u8, 34> request{};
            auto [ec, n] = co_await capy::read(requests, capy::mutable_buffer(request.data(), request.size()));
            if (ec || n != request.size())
                co_return {ec ? ec : std::make_error_code(std::errc::broken_pipe)};
            csio::tcp_socket local(context);
            auto [connect_error] = co_await local.connect(
                csio::endpoint{csio::ipv4_address::loopback(), load_uint<u16>(request.data())});
            if (connect_error)
                continue; // The caller may have canceled this dial.
            auto [write_error, written] = co_await capy::write(local, capy::const_buffer(request.data() + 2, 32));
            if (!write_error && written == 32)
                start_flow(std::move(local), config.target_port);
        }
    }
#else
    tunnel_pool pool;
    if (!config.setup.target) {
        auto &setup = config.setup;
        if (!setup.resource.empty())
            setup.slot = u16(pool.acquire(setup.resource, setup.mask(), setup.slot));
        config.virtual_ip = {127, 9, u8(setup.slot >> 8), u8(setup.slot)};
    }
#endif
    csio::tcp_acceptor acceptor(context);
    std::shared_ptr<capture_type> capture;
#ifdef _WIN32
    if (auto error = acceptor.open(); error)
        co_return {error};
    if (auto error = acceptor.bind({csio::ipv4_address::loopback(), config.listener_port}); error)
        co_return {error};
    if (auto error = acceptor.listen(); error)
        co_return {error};
    if (config.divert_ip != 0) {
        capture = std::make_shared<capture_type>(config.divert_ip, acceptor.local_endpoint().port(),
                                                 config.setup.mask());
    }
#else
    if (config.virtual_ip[0]) {
        // The capture process selects its own account. Neither the caller nor
        // the SSH peer can name a different cgroup.
        auto group = "/sys/fs/cgroup/user.slice/user-" + std::to_string(getuid()) + ".slice";
        capture = std::make_shared<capture_type>(group, config.listener_port);
        if (auto error = capture->update_destination(config.virtual_ip, config.setup.mask(), true);
            error)
            co_return {error};
        const int listener = capture->release_tcp_listener();
        if (auto error = acceptor.assign(listener); error) {
            close(listener);
            co_return {error};
        }
    } else {
        if (auto error = acceptor.open(); error)
            co_return {error};
        if (auto error = acceptor.bind({csio::ipv4_address::loopback(), config.listener_port});
            error)
            co_return {error};
        if (auto error = acceptor.listen(); error)
            co_return {error};
    }
#endif
    auto udp_flows = std::make_shared<udp_flow_table>();
    std::jthread udp_reader;
    if (capture && (config.setup.mask() & 2)) {
        udp_reader = std::jthread([capture, multiplexer, udp_flows, executor, low_latency = config.setup.profile == 4](std::stop_token stop) {
            auto deliver = [&](udp_packet packet) {
                const flow_key key = udp_key(packet);
                std::shared_ptr<udp_association> association;
                bool start = false;
                {
                    std::lock_guard lock(udp_flows->mutex);
                    auto it = udp_flows->entries.find(key);
                    if (it != udp_flows->entries.end()) {
                        association = it->second;
                    } else if (udp_flows->entries.size() < 4096) {
                        association = std::make_shared<udp_association>();
                        association->route = udp_route_for(packet);
                        association->low_latency = low_latency;
                        udp_flows->entries.emplace(key, association);
                        start = true;
                    }
                }
                if (!association)
                    return;
                if (!association->push(std::move(packet.payload)))
                    return;
                if (start) {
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
                }
            };
#ifdef _WIN32
            udp_packet packet;
            while (!stop.stop_requested() && capture->receive_udp(&packet))
                deliver(std::move(packet));
#else
            vec<udp_packet> packets;
            while (!stop.stop_requested()) {
                if (auto error = capture->receive_udp_batch(&packets); error) {
                    spdlog::error("eBPF UDP packet pump failed: {}", error.message());
                    return;
                }
                for (auto &packet : packets)
                    deliver(std::move(packet));
            }
#endif
        });
    }
    auto [ready_error] = co_await startup.confirm(config.setup.slot, config.announced);
    if (ready_error) {
#ifdef _WIN32
        if (capture)
            capture->stop();
#endif
        co_return {ready_error};
    }
    spdlog::info("Yamux tunnel listening on 127.0.0.1:{}", acceptor.local_endpoint().port());
    for (;;) {
        auto [error, local] = co_await acceptor.accept();
        if (error) {
#ifdef _WIN32
            if (capture)
                capture->stop();
#endif
            udp_reader.request_stop();
            co_return {error};
        }
        u16 destination_port = config.target_port;
        uint16_t reflected_port = 0;
        if (capture) {
            reflected_port = local.remote_endpoint().port();
            destination_port = capture->claim(reflected_port);
            if (destination_port == 0) {
                local.close();
                continue;
            }
        }
        start_flow(std::move(local), destination_port, capture, reflected_port);
    }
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

template task<results<>> run_tunnel_client(csio::io_context &, ssh_channel_stream &, tunnel_client_config);
template task<results<>> run_tunnel_client(csio::io_context &, stdio_stream &, tunnel_client_config);
#ifdef _WIN32
template task<results<>> run_tunnel_client(csio::io_context &, vsock_stream &, tunnel_client_config);
#endif

} // namespace ssho
