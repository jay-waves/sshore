#pragma once

#ifndef _WIN32

#include <array>
#include <compare>
#include <cstdint>
#include <mutex>
#include <span>
#include <string>
#include <system_error>
#include <tuple>
#include <utility>
#include <vector>

#include "datagram.h"
#include "types.hpp"

struct redirect;

struct ssho_route {
    uint64_t cookie;
    uint8_t ip[4];
    uint16_t port;
};

struct ssho_udp_binding {
    uint64_t cookie;
    uint8_t ip[4], relay[4];
    uint16_t port;
    bool operator==(const ssho_udp_binding &) const = default;
    auto operator<=>(const ssho_udp_binding &other) const {
        return std::tie(cookie, ip, relay, port) <=>
               std::tie(other.cookie, other.ip, other.relay, other.port);
    }
};

struct ssho_udp_key {
    ssho_udp_binding binding;
    uint8_t peer[4];
    uint16_t source;
    bool operator==(const ssho_udp_key &) const = default;
    auto operator<=>(const ssho_udp_key &other) const {
        return std::tie(binding, peer, source) <=>
               std::tie(other.binding, other.peer, other.source);
    }
};

struct ssho_udp_input {
    uint8_t *head;
    uint8_t *tail;
    ssho_udp_key key;
    uint32_t size, run;
};

using ssho_udp_reply = reply<ssho_udp_key>;
static_assert(sizeof(ssho_udp_binding) == 24);
static_assert(sizeof(ssho_udp_key) == 32);
static_assert(sizeof(ssho_udp_input) == 56);
static_assert(sizeof(ssho_udp_reply) == 48);

extern "C" {
int ssho_listen_pair(const char *target, uint16_t port, int *fds);
int ssho_bpf_open(const char *path, uint16_t port, redirect **out);
void ssho_bpf_close(redirect *redirect);
int ssho_bpf_update(redirect *redirect, const uint8_t *ip, uint8_t protocol, int enabled);
int ssho_bpf_resolve(redirect *redirect, const uint8_t *ip, uint16_t relay_port, ssho_route *route);
int ssho_receive_batch(int fd, ssho_udp_input *slots, size_t count, size_t head);
void ssho_bpf_route_udp(redirect *redirect, ssho_udp_input *slots, size_t count);
void ssho_bpf_release_udp(redirect *redirect, const ssho_udp_binding *binding);
size_t ssho_bpf_send_udp(redirect *redirect, int fd, ssho_udp_reply *const *items, size_t count);
}

namespace ssho {

struct ebpf_tcp_route {
    uint64_t cookie = 0;
    arr<uint8_t, 4> address{};
    uint16_t port = 0;
};

struct ebpf_udp_datagram {
    ssho_udp_key route{};
    vec<u8> payload;
    uint32_t run = 0;
};

class ebpf_tunnel final {
public:
    ebpf_tunnel(str cgroup_path, uint16_t relay_port);
    ~ebpf_tunnel();

    ebpf_tunnel(const ebpf_tunnel &) = delete;
    ebpf_tunnel &operator=(const ebpf_tunnel &) = delete;

    int tcp_listener() const noexcept {
        return tcp_listener_;
    }
    int udp_socket() const noexcept {
        return udp_socket_;
    }
    uint16_t relay_port() const noexcept {
        return relay_port_;
    }
    int release_tcp_listener() noexcept {
        return std::exchange(tcp_listener_, -1);
    }

    uint16_t claim(uint16_t) noexcept;

    error_code update_destination(const arr<u8, 4> &address, uint8_t protocol,
                                  bool enabled) noexcept;
    error_code resolve_tcp(const arr<u8, 4> &relay_address, uint16_t relay_port,
                           ebpf_tcp_route *route) noexcept;
    error_code receive_udp_batch(vec<ebpf_udp_datagram> *packets) noexcept;
    error_code send_udp(const ssho_udp_key &route, std::span<const u8> payload) noexcept;
    void release_udp(const ssho_udp_key &route) noexcept;

private:
    redirect *redirect_ = nullptr;
    int tcp_listener_ = -1;
    int udp_socket_ = -1;
    uint16_t relay_port_ = 0;
    mutable std::mutex mutex_;
};

} // namespace ssho

#endif
