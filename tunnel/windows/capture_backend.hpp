#pragma once

#include "tunnel_client.hpp"
#include <boost/corosio/tcp_acceptor.hpp>
#include <spdlog/spdlog.h>
#include <stop_token>
#include "divert_tcp.hpp"

namespace ssho::capture {
using capture_type = divert_tcp;
using flow_key = tuple;
using udp_route = datagram;
using udp_packet = divert_tcp::udp_packet;

inline u16 udp_port(const flow_key &key) {
    return key.dport;
}
inline flow_key udp_key(const udp_packet &packet) {
    return packet.route.tuple;
}
inline udp_route udp_route_for(const udp_packet &packet) {
    return packet.route;
}

inline error_code send_reply(capture_type &capture, const udp_route &route, std::span<const u8> data) {
    auto error = capture.send_udp(route.tuple.dport % 4, udp_packet{route, {}}, data);
    return {static_cast<int>(error), std::system_category()};
}

inline void release_route(capture_type &, const udp_route &) {}
inline void stop_capture(capture_type &capture) { capture.stop(); }
inline void finish_claim(capture_type &capture, u16 port) { capture.finish(port); }

inline void receive_packets(capture_type &capture, std::stop_token stop, auto deliver) {
    udp_packet packet;
    while (!stop.stop_requested() && capture.receive_udp(&packet))
        deliver(std::move(packet));
}

struct listener {
    error_code open(csio::tcp_acceptor &acceptor, tunnel_client_config &config, arc<capture_type> &capture) {
        if (auto error = acceptor.open())
            return error;
        if (auto error = acceptor.bind({csio::ipv4_address::loopback(), config.listener_port}))
            return error;
        if (auto error = acceptor.listen())
            return error;
        if (config.divert_ip)
            capture = std::make_shared<capture_type>(config.divert_ip, acceptor.local_endpoint().port(),
                                                     config.setup.mask());
        return {};
    }
};
} // namespace ssho::capture
