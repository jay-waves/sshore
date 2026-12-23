#pragma once

#include "tunnel_client.hpp"
#include <boost/corosio/tcp_acceptor.hpp>
#include <spdlog/spdlog.h>
#include <stop_token>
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
inline void stop_capture(capture_type &) {}
inline void finish_claim(capture_type &, u16) {}

inline void receive_packets(capture_type &capture, std::stop_token stop, auto deliver) {
    vec<udp_packet> packets;
    while (!stop.stop_requested()) {
        if (auto error = capture.receive_udp_batch(&packets); error) {
            spdlog::error("eBPF UDP packet pump failed: {}", error.message());
            return;
        }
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
