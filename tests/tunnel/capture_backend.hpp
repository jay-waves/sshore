#pragma once
#include "coroutines.hpp"
#include "tunnel_client.hpp"
#include "ssh_client.hpp"
#include <boost/corosio/tcp_acceptor.hpp>
#include <cstdlib>
#include <span>
#include <stdexcept>

// Exercise the real SSH, Yamux, startup and relay code on unprivileged CI.
// The test supplies two loopback ports instead of installing packet filters.
namespace ssho::capture {
inline u16 test_port(const char *key) {
    const auto *text = std::getenv(key);
    u16 port{};
    if (!text || !parse_port(text, &port)) throw std::invalid_argument(key);
    return port;
}
struct capture_type {
    u16 destination = test_port("SSHO_PROBE_TARGET");
    u16 claim(u16) const { return destination; }
};
struct listener {
    error_code open(csio::tcp_acceptor &acceptor, tunnel_client_config &, opt<capture_type> &capture) {
        capture.emplace();
        if (auto ec = acceptor.open()) return ec;
        if (auto ec = acceptor.bind({csio::ipv4_address::loopback(), test_port("SSHO_PROBE_LISTEN")})) return ec;
        return acceptor.listen();
    }
};
inline void finish_claim(capture_type &, u16) {}
inline bool needs_pump(u8) { return false; }
using flow_key = u16;
using udp_route = u16;
inline constexpr usize reply_header_size = 0;
struct udp_packet { vec<u8> payload; };
inline u16 udp_port(flow_key key) { return key; }
inline flow_key udp_key(const udp_packet &) { return {}; }
inline udp_route udp_route_for(const udp_packet &) { return {}; }
inline void release_route(capture_type &, udp_route) {}
inline error_code send_reply(capture_type &, udp_route, std::span<u8>) {
    return std::make_error_code(std::errc::not_supported);
}
inline task<results<>> receive_packets(csio::io_context &, capture_type &, auto) {
    co_return {std::make_error_code(std::errc::not_supported)};
}
} // namespace ssho::capture
