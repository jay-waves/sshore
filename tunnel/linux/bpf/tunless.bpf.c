// SPDX-License-Identifier: GPL-2.0-only OR MIT
#include <linux/bpf.h>
#include <linux/in.h>
#include <linux/types.h>

#define SEC(name) __attribute__((section(name), used))
#define __uint(name, val) int (*name)[val]
#define __type(name, val) val *name
#define AF_INET 2
#define TUNLESS_PROTOCOL_CONNECTED 0x80
#define TUNLESS_PROTOCOL_MASK 0x7f

static void *(*bpf_map_lookup_elem)(void *map, const void *key) = (void *)BPF_FUNC_map_lookup_elem;
static long (*bpf_map_update_elem)(void *map, const void *key, const void *value,
                                   __u64 flags) = (void *)BPF_FUNC_map_update_elem;
static __u64 (*bpf_get_socket_cookie)(void *ctx) = (void *)BPF_FUNC_get_socket_cookie;
static __u64 (*bpf_get_current_uid_gid)(void) = (void *)BPF_FUNC_get_current_uid_gid;
static __u64 (*bpf_get_current_pid_tgid)(void) = (void *)BPF_FUNC_get_current_pid_tgid;
static __u64 (*bpf_get_current_cgroup_id)(void) = (void *)BPF_FUNC_get_current_cgroup_id;

#include "../redirect.h"

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, struct config_value);
} config_map SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_LRU_HASH);
    __uint(max_entries, 65536);
    __type(key, __u64);
    __type(value, struct original_value);
} original_map SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_LRU_HASH);
    __uint(max_entries, 65536);
    __type(key, struct tuple_key);
    __type(value, __u64);
} tuple_map SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_LRU_HASH);
    __uint(max_entries, 65536);
    __type(key, __u32);
    __type(value, struct udp_route);
} udp_relay_map SEC(".maps");

// One exact IPv4 key per active import. The two protocols can have
// different SSH carriers and are registered and removed independently.
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 65534);
    __uint(map_flags, BPF_F_NO_PREALLOC);
    __type(key, __u32);
    __type(value, __u8);
} dest4 SEC(".maps");

static __always_inline int imported(__u32 addr, __u32 protocol) {
    if (__builtin_bswap32(addr) >> 16 != 0x7f09)
        return 0;
    __u8 *mask = bpf_map_lookup_elem(&dest4, &addr);
    if (!mask)
        return 0;
    if (protocol == IPPROTO_TCP)
        return *mask & 1;
    if (protocol == IPPROTO_UDP)
        return *mask & 2;
    return 0;
}

static __always_inline struct config_value *config(void) {
    __u32 key = 0;
    struct config_value *cfg = bpf_map_lookup_elem(&config_map, &key);
    return cfg && cfg->uid == (__u32)bpf_get_current_uid_gid() ? cfg : 0;
}

static __always_inline __u32 relay_address(__u64 cookie) {
    __u32 ip = 0x7f000000 | ((__u32)cookie & 0x00ffffff);
    // Keep relay sockets outside the virtual destination pool.
    if ((ip >> 16) == 0x7f09)
        ip ^= 0x00800000;
    return __builtin_bswap32(ip);
}

// A single LRU entry binds the full cookie to its destination. Never replace
// another socket that happens to share the relay's 24 address bits.
static __always_inline int udp_route(struct bpf_sock_addr *ctx, __u64 cookie,
                                     struct config_value *cfg, int connected) {
    __u32 relay = relay_address(cookie);
    struct udp_route *old = bpf_map_lookup_elem(&udp_relay_map, &relay);
    if (old && old->cookie != cookie)
        return 1;
    if (old && !connected) {
        if (old->original.protocol & TUNLESS_PROTOCOL_CONNECTED)
            return 1;
        if (old->original.port != ctx->user_port || *(__u32 *)old->original.addr != ctx->user_ip4)
            return 0;
    } else {
        struct udp_route route = {.cookie = cookie};
        __builtin_memcpy(route.original.addr, &ctx->user_ip4, 4);
        route.original.port = ctx->user_port;
        route.original.family = AF_INET;
        route.original.protocol = IPPROTO_UDP | (connected ? TUNLESS_PROTOCOL_CONNECTED : 0);
        route.original.pid = bpf_get_current_pid_tgid() >> 32;
        route.original.cgroup_id = bpf_get_current_cgroup_id();
        if (bpf_map_update_elem(&udp_relay_map, &relay, &route, old ? BPF_EXIST : BPF_NOEXIST))
            return 1;
    }
    ctx->user_ip4 = relay;
    ctx->user_port = cfg->listen_port;
    return 1;
}

SEC("cgroup/connect4")
int connect4(struct bpf_sock_addr *ctx) {
    if (!imported(ctx->user_ip4, ctx->protocol))
        return 1;
    struct config_value *cfg = config();
    if (!cfg)
        return 1;
    __u64 cookie = bpf_get_socket_cookie(ctx);
    if (!cookie)
        return 1;
    if (ctx->protocol == IPPROTO_UDP)
        return udp_route(ctx, cookie, cfg, 1);
    struct original_value orig = {};
    __builtin_memcpy(orig.addr, &ctx->user_ip4, sizeof(ctx->user_ip4));
    orig.port = ctx->user_port;
    orig.family = AF_INET;
    orig.protocol = ctx->protocol;
    orig.pid = bpf_get_current_pid_tgid() >> 32;
    orig.cgroup_id = bpf_get_current_cgroup_id();
    if (bpf_map_update_elem(&original_map, &cookie, &orig, BPF_ANY))
        return 1;
    ctx->user_ip4 = cfg->listen_ip4;
    ctx->user_port = cfg->listen_port;
    return 1;
}

SEC("sockops")
int established(struct bpf_sock_ops *ctx) {
    if (ctx->op != BPF_SOCK_OPS_ACTIVE_ESTABLISHED_CB)
        return 1;
    __u64 cookie = bpf_get_socket_cookie(ctx);
    if (!cookie || !bpf_map_lookup_elem(&original_map, &cookie))
        return 1;
    struct tuple_key tuple = {};
    if (ctx->family == AF_INET) {
        __builtin_memcpy(tuple.addr, &ctx->local_ip4, sizeof(ctx->local_ip4));
        tuple.family = AF_INET;
    } else {
        return 1;
    }
    tuple.port = __builtin_bswap16((__u16)ctx->local_port);
    tuple.protocol = IPPROTO_TCP;
    bpf_map_update_elem(&tuple_map, &tuple, &cookie, BPF_ANY);
    return 1;
}

static __always_inline int sendmsg4(struct bpf_sock_addr *ctx) {
    if (ctx->protocol != IPPROTO_UDP || !imported(ctx->user_ip4, IPPROTO_UDP))
        return 1;
    struct config_value *cfg = config();
    if (!cfg)
        return 1;
    __u64 cookie = bpf_get_socket_cookie(ctx);
    if (!cookie)
        return 1;
    return udp_route(ctx, cookie, cfg, 0);
}

SEC("cgroup/sendmsg4")
int udp_sendmsg4(struct bpf_sock_addr *ctx) {
    return sendmsg4(ctx);
}

SEC("cgroup/recvmsg4")
int udp_recvmsg4(struct bpf_sock_addr *ctx) {
    __u64 cookie = bpf_get_socket_cookie(ctx);
    __u32 relay = relay_address(cookie);
    struct udp_route *route = bpf_map_lookup_elem(&udp_relay_map, &relay);
    if (route && route->cookie == cookie && ctx->user_ip4 == relay) {
        __builtin_memcpy(&ctx->user_ip4, route->original.addr, 4);
        ctx->user_port = route->original.port;
    }
    return 1;
}

char LICENSE[] SEC("license") = "GPL";
