#include "ebpf_tunnel.hpp"

#include <arpa/inet.h>
#include <sys/socket.h>
#include <unistd.h>

#include <algorithm>
#include <cerrno>
#include <cstring>
#include <stdexcept>

namespace ssho {

ebpf_tunnel::ebpf_tunnel(str cgroup_path, uint16_t relay_port) {
    if (cgroup_path.empty())
        throw std::invalid_argument("eBPF tunnel requires a cgroup v2 path");
    int sockets[2] = {-1, -1};
    int error = ssho_listen_pair(relay_port, sockets);
    if (error != 0)
        throw std::system_error(error, std::generic_category());
    tcp_listener_ = sockets[0];
    udp_socket_ = sockets[1];

    sockaddr_in local{};
    socklen_t length = sizeof(local);
    if (getsockname(tcp_listener_, reinterpret_cast<sockaddr *>(&local), &length)) {
        error = errno;
        close(tcp_listener_);
        close(udp_socket_);
        tcp_listener_ = udp_socket_ = -1;
        throw std::system_error(error, std::generic_category());
    }
    error = ssho_bpf_open(cgroup_path.c_str(), ntohs(local.sin_port), &redirect_);
    if (error != 0) {
        close(tcp_listener_);
        close(udp_socket_);
        tcp_listener_ = udp_socket_ = -1;
        throw std::system_error(error, std::generic_category());
    }
}

ebpf_tunnel::~ebpf_tunnel() {
    if (redirect_ != nullptr)
        ssho_bpf_close(redirect_);
    if (tcp_listener_ >= 0)
        close(tcp_listener_);
    if (udp_socket_ >= 0)
        close(udp_socket_);
}

error_code ebpf_tunnel::update_destination(const arr<uint8_t, 4> &address, uint8_t protocol,
                                           bool enabled) noexcept {
    if (redirect_ == nullptr)
        return std::make_error_code(std::errc::bad_file_descriptor);
    const int error = ssho_bpf_update(redirect_, address.data(), protocol, enabled ? 1 : 0);
    return error == 0 ? error_code{} : error_code(error, std::generic_category());
}

error_code ebpf_tunnel::resolve_tcp(const arr<uint8_t, 4> &relay_address, uint16_t relay_port,
                                    ebpf_tcp_route *route) noexcept {
    if (route == nullptr)
        return std::make_error_code(std::errc::invalid_argument);
    if (redirect_ == nullptr)
        return std::make_error_code(std::errc::bad_file_descriptor);
    ssho_route native{};
    const int error = ssho_bpf_resolve(redirect_, relay_address.data(), relay_port, &native);
    if (error == 0) {
        route->cookie = native.cookie;
        std::copy(std::begin(native.ip), std::end(native.ip), route->address.begin());
        route->port = native.port;
    }
    return error == 0 ? error_code{} : error_code(error, std::generic_category());
}

uint16_t ebpf_tunnel::claim(uint16_t peer_port) noexcept {
    constexpr arr<uint8_t, 4> loopback = {127, 0, 0, 1};
    ebpf_tcp_route route;
    if (resolve_tcp(loopback, peer_port, &route))
        return 0;
    return route.port;
}

error_code ebpf_tunnel::receive_udp_batch(vec<ebpf_udp_datagram> *packets) noexcept {
    if (packets == nullptr)
        return std::make_error_code(std::errc::invalid_argument);
    packets->clear();
    try {
        receive_storage_.resize(udpBatchLimit * udpPayloadLimit);
        arr<ssho_udp_input, udpBatchLimit> inputs{};
        for (size_t i = 0; i < inputs.size(); ++i)
            inputs[i].data = receive_storage_.data() + i * udpPayloadLimit;
        const int count = ssho_receive_batch(udp_socket_, inputs.data(), inputs.size());
        if (count < 0) {
            if (count == -EAGAIN || count == -EWOULDBLOCK)
                return {};
            return {-count, std::generic_category()};
        }
        if (count == 0)
            return {};
        ssho_bpf_route_udp(redirect_, inputs.data(), static_cast<size_t>(count));
        packets->reserve(static_cast<size_t>(count));
        for (int i = 0; i < count; ++i) {
            if (inputs[i].key.binding.cookie == 0)
                continue;
            ebpf_udp_datagram packet;
            packet.route = inputs[i].key;
            packet.payload.assign(inputs[i].data, inputs[i].data + inputs[i].size);
            packets->push_back(std::move(packet));
        }
    } catch (const std::bad_alloc &) {
        packets->clear();
        return std::make_error_code(std::errc::not_enough_memory);
    } catch (...) {
        packets->clear();
        return std::make_error_code(std::errc::io_error);
    }
    return {};
}

error_code ebpf_tunnel::send_udp(const ssho_udp_key &route, std::span<const u8> payload) noexcept {
    if (payload.size() > udpPayloadLimit)
        return std::make_error_code(std::errc::message_size);
    if (redirect_ == nullptr || udp_socket_ < 0)
        return std::make_error_code(std::errc::bad_file_descriptor);
    ssho_udp_reply reply{route, const_cast<uint8_t *>(payload.data()),
                         static_cast<uint32_t>(payload.size()), 0};
    ssho_udp_reply *items[] = {&reply};
    if (ssho_bpf_send_udp(redirect_, udp_socket_, items, 1) != 1)
        return std::make_error_code(std::errc::resource_unavailable_try_again);
    return reply.error == 0 ? error_code{} : error_code(reply.error, std::generic_category());
}

void ebpf_tunnel::release_udp(const ssho_udp_key &route) noexcept {
    if (redirect_ != nullptr)
        ssho_bpf_release_udp(redirect_, &route.binding);
}

} // namespace ssho
