#pragma once

#include "tunnel_client.hpp"
#include "byte_order.hpp"
#include <boost/corosio/tcp_acceptor.hpp>
#include <spdlog/spdlog.h>
#include <array>
#include <boost/capy/ex/this_coro.hpp>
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

inline constexpr usize reply_header_size = udpReplyHeader;
inline error_code send_reply(capture_type &capture, const udp_route &route, std::span<u8> data) {
    auto error = capture.send_udp(route, data);
    return {static_cast<int>(error), std::system_category()};
}

inline void release_route(capture_type &, const udp_route &) {}
inline void finish_claim(capture_type &capture, u16 port) { capture.finish(port); }

// WinDivert also reinjects the intercepted TCP packets.
inline bool needs_pump(u8) { return true; }

task<results<>> receive_packets(csio::io_context &context, capture_type &capture, auto deliver) {
    csio::win_object_handle event(context);
    auto handle = CreateEventW(nullptr, TRUE, FALSE, nullptr);
    if (!handle)
        co_return {error_code(GetLastError(), std::system_category())};
    if (auto error = event.assign(reinterpret_cast<uintptr_t>(handle))) {
        CloseHandle(handle);
        co_return {error};
    }
    vec<u8> data(udpBatchLimit * 65575);
    arr<datagram, udpBatchLimit> packets{};
    const auto stop = co_await capy::this_coro::stop_token;
    while (!stop.stop_requested()) {
        auto [error, count] = co_await capture.receive(event, data, packets.data());
        if (error)
            co_return {error};
        for (const auto &packet : std::span(packets).first(count)) {
            const auto *begin = data.data() + packet.offset;
            deliver(udp_packet{packet, {begin, begin + packet.size}});
        }
    }
    co_return {std::make_error_code(std::errc::operation_canceled)};
}

struct listener {
    error_code open(csio::tcp_acceptor &acceptor, tunnel_client_config &config, arc<capture_type> &capture) {
        if (auto error = acceptor.open())
            return error;
        if (auto error = acceptor.bind({csio::ipv4_address::loopback(), 0}))
            return error;
        if (auto error = acceptor.listen())
            return error;
        auto ip = byte_order<std::endian::big>(0x7f090000u | config.setup.slot);
        capture = std::make_shared<capture_type>(ip, acceptor.local_endpoint().port(), config.setup.mask());
        return {};
    }
};
} // namespace ssho::capture
