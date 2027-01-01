#pragma once
#include "coroutines.hpp"

#include "tunnel_client.hpp"
#include <boost/corosio/tcp_acceptor.hpp>
#include <spdlog/spdlog.h>
#include <boost/corosio/udp_socket.hpp>
#include <fcntl.h>
#include "ebpf_tunnel.hpp"
#include "tunnel_pool.hpp"
#include <unistd.h>

namespace ssho::capture {
using capture_type = ebpf_tunnel;
using flow_key = ssho_udp_key;
using udp_route = ssho_udp_key;
using udp_packet = ebpf_udp_datagram;

inline u16 udp_port(const flow_key &key) {
    return key.binding.port;
}
inline flow_key udp_key(const udp_packet &packet) {
    return packet.route;
}
inline udp_route udp_route_for(const udp_packet &packet) {
    return packet.route;
}

inline constexpr usize reply_header_size = 0;
inline error_code send_reply(capture_type &capture, const udp_route &route, std::span<const u8> data) {
    return capture.send_udp(route, data);
}

inline void release_route(capture_type &capture, const udp_route &route) { capture.release_udp(route); }
inline void finish_claim(capture_type &, u16) {}

inline bool needs_pump(u8 mask) { return (mask & 2) != 0; }

task<results<>> receive_packets(csio::io_context &context, capture_type &capture, auto deliver) {
    // Corosio owns the readiness descriptor. Replies still use the original socket.
    csio::udp_socket reader(context);
    const int fd = fcntl(capture.udp_socket(), F_DUPFD_CLOEXEC, 0);
    if (fd < 0)
        co_return {error_code(errno, std::generic_category())};
    if (auto error = reader.assign(fd)) {
        close(fd);
        co_return {error};
    }
    vec<udp_packet> packets;
    for (;;) {
        auto [error] = co_await reader.wait(csio::wait_type::read);
        if (error)
            co_return {error};
        if (auto ec = capture.receive_udp_batch(&packets))
            co_return {ec};
        for (auto &packet : packets)
            deliver(std::move(packet));
    }
}

struct listener {
    tunnel_pool pool;
    error_code open(csio::tcp_acceptor &acceptor, tunnel_client_config &config, opt<capture_type> &capture) {
        auto &setup = config.setup;
        if (!setup.target)
            setup.slot = u16(pool.acquire(setup.resource, setup.mask(), setup.slot));
        const arr<u8, 4> ip{127, 9, u8(setup.slot >> 8), u8(setup.slot)};
        capture.emplace(0);
        if (auto error = capture->update_destination(ip, setup.mask(), true))
            return error;
        const int fd = capture->release_tcp_listener();
        if (auto error = acceptor.assign(fd); error) {
            close(fd);
            return error;
        }
        return {};
    }
};
} // namespace ssho::capture
