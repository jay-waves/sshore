#pragma once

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
    error_code open(csio::tcp_acceptor &acceptor, tunnel_client_config &config, arc<capture_type> &capture) {
        if (!config.setup.target) {
            auto &setup = config.setup;
            if (!setup.resource.empty())
                setup.slot = u16(pool.acquire(setup.resource, setup.mask(), setup.slot));
            config.virtual_ip = {127, 9, u8(setup.slot >> 8), u8(setup.slot)};
        }
        if (config.virtual_ip[0]) {
            // The capture process selects its own account. Neither the caller nor
            // the SSH peer can name a different cgroup.
            auto group = "/sys/fs/cgroup/user.slice/user-" + std::to_string(getuid()) + ".slice";
            capture = std::make_shared<capture_type>(group, config.listener_port);
            if (auto error = capture->update_destination(config.virtual_ip, config.setup.mask(), true);
                error)
                return error;
            const int fd = capture->release_tcp_listener();
            if (auto error = acceptor.assign(fd); error) {
                close(fd);
                return error;
            }
            return {};
        }
        if (auto error = acceptor.open())
            return error;
        if (auto error = acceptor.bind({csio::ipv4_address::loopback(), config.listener_port}))
            return error;
        if (auto error = acceptor.listen())
            return error;
        return {};
    }
};
} // namespace ssho::capture
