#pragma once

#include <array>
#include <compare>
#include <cstdint>
#include <span>
#include <string>
#include <system_error>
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
    auto operator<=>(const ssho_udp_binding &) const = default;
};

struct ssho_udp_key {
    ssho_udp_binding binding;
    uint8_t peer[4];
    uint16_t source;
    auto operator<=>(const ssho_udp_key &) const = default;
};

struct ssho_udp_input {
    uint8_t *data;
    ssho_udp_key key;
    uint32_t size;
};

using ssho_udp_reply = reply<ssho_udp_key>;
static_assert(sizeof(ssho_udp_binding) == 24);
static_assert(sizeof(ssho_udp_key) == 32);
static_assert(sizeof(ssho_udp_input) == 48);
static_assert(sizeof(ssho_udp_reply) == 48);

int ssho_listen_pair(uint16_t port, int *fds);
int ssho_bpf_open(const char *path, uint16_t port, redirect **out);
void ssho_bpf_close(redirect *redirect);
int ssho_bpf_update(redirect *redirect, const uint8_t *ip, uint8_t protocol, int enabled);
int ssho_bpf_resolve(redirect *redirect, const uint8_t *ip, uint16_t relay_port, ssho_route *route);
int ssho_receive_batch(int fd, ssho_udp_input *slots, size_t count);
void ssho_bpf_route_udp(redirect *redirect, ssho_udp_input *slots, size_t count);
void ssho_bpf_release_udp(redirect *redirect, const ssho_udp_binding *binding);
size_t ssho_bpf_send_udp(redirect *redirect, int fd, ssho_udp_reply *const *items, size_t count);

namespace ssho {

struct ebpf_tcp_route {
    uint64_t cookie = 0;
    arr<uint8_t, 4> address{};
    uint16_t port = 0;
};

struct ebpf_udp_datagram {
    ssho_udp_key route{};
    vec<u8> payload;
};

class ebpf_tunnel final {
public:
    ebpf_tunnel(str cgroup_path, uint16_t relay_port);
    ~ebpf_tunnel();

    ebpf_tunnel(const ebpf_tunnel &) = delete;
    ebpf_tunnel &operator=(const ebpf_tunnel &) = delete;

    int udp_socket() const noexcept {
        return udp_socket_;
    }
    int release_tcp_listener() noexcept {
        return std::exchange(tcp_listener_, -1);
    }

    uint16_t claim(uint16_t peer_port) noexcept;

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
    // Only the UDP reader touches the receive slab.
    vec<u8> receive_storage_;
};

} // namespace ssho
