#define _GNU_SOURCE
#include <stdint.h>
#include <sys/socket.h>
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include "redirect.h"

// Public libbpf.so.1 ABI. Only opaque handles cross the library boundary.
struct bpf_object;
struct bpf_program;
struct bpf_link;
struct bpf_object *bpf_object__open_mem(const void *, size_t, const void *);
int bpf_object__load(struct bpf_object *);
void bpf_object__close(struct bpf_object *);
int bpf_object__find_map_fd_by_name(const struct bpf_object *, const char *);
struct bpf_program *bpf_object__next_program(const struct bpf_object *, struct bpf_program *);
struct bpf_link *bpf_program__attach_cgroup(const struct bpf_program *, int);
int bpf_link__destroy(struct bpf_link *);
int bpf_map_lookup_elem(int, const void *, void *);
int bpf_map_update_elem(int, const void *, const void *, __u64);
int bpf_map_delete_elem(int, const void *);

asm(".pushsection .rodata\n"
    ".balign 8\n"
    "program_start: .incbin \"native/bpf/tunless_bpf.o\"\n"
    "program_end: .popsection");
extern const char program_start[], program_end[];

struct redirect {
    struct bpf_object *object;
    struct bpf_link *links[4];
    int destinations, tuples, relays, originals;
};

void SshoBpfClose(struct redirect *r)
{
    for (size_t i = 0; i < sizeof r->links / sizeof r->links[0]; i++)
        bpf_link__destroy(r->links[i]);
    bpf_object__close(r->object);
    free(r);
}

int SshoBpfOpen(const char *path, uint16_t port, struct redirect **out)
{
    int error;
    int fd = open(path, O_DIRECTORY | O_CLOEXEC);
    if (fd < 0)
        return errno;
    struct redirect *r = calloc(1, sizeof *r);
    if (!r) {
        close(fd);
        return ENOMEM;
    }
    r->object = bpf_object__open_mem(program_start, program_end - program_start, NULL);
    if (!r->object || bpf_object__load(r->object))
        goto fail;

    struct config_value config = {htonl(INADDR_LOOPBACK), htons(port)};
    int cfg = bpf_object__find_map_fd_by_name(r->object, "config_map");
    if (bpf_map_update_elem(cfg, &(uint32_t){0}, &config, 0))
        goto fail;
    r->destinations = bpf_object__find_map_fd_by_name(r->object, "dest4");
    r->tuples = bpf_object__find_map_fd_by_name(r->object, "tuple_map");
    r->relays = bpf_object__find_map_fd_by_name(r->object, "udp_relay_map");
    r->originals = bpf_object__find_map_fd_by_name(r->object, "original_map");

    struct bpf_program *prog = NULL;
    for (size_t i = 0; i < sizeof r->links / sizeof r->links[0]; i++) {
        prog = bpf_object__next_program(r->object, prog);
        if (!prog) {
            errno = EINVAL;
            goto fail;
        }
        r->links[i] = bpf_program__attach_cgroup(prog, fd);
        if (!r->links[i])
            goto fail;
    }
    close(fd);
    *out = r;
    return 0;
fail:
    error = errno;
    close(fd);
    SshoBpfClose(r);
    return error;
}

int SshoBpfUpdate(struct redirect *r, const uint8_t *ip, uint8_t proto, int enable)
{
    uint8_t mask = 0;
    if (bpf_map_lookup_elem(r->destinations, ip, &mask) && errno != ENOENT)
        return errno;
    mask = enable ? mask | proto : mask & ~proto;
    if (mask)
        return bpf_map_update_elem(r->destinations, ip, &mask, 0) ? errno : 0;
    return bpf_map_delete_elem(r->destinations, ip) && errno != ENOENT ? errno : 0;
}

struct route {
    uint64_t cookie;
    uint8_t ip[4];
    uint16_t port;
};

static int valid(const struct original_value *v, int proto)
{
    return v->family == AF_INET && v->port && v->pid && v->pid <= INT32_MAX &&
           (v->protocol == proto || (proto == IPPROTO_UDP && v->protocol == (IPPROTO_UDP | 0x80)));
}

int SshoBpfResolve(struct redirect *r, const uint8_t *ip, uint16_t peer_port, struct route *out)
{
    struct tuple_key key = {.family = AF_INET, .protocol = IPPROTO_TCP, .port = htons(peer_port)};
    memcpy(key.addr, ip, 4);
    struct original_value v;
    if (bpf_map_lookup_elem(r->tuples, &key, &out->cookie) ||
        bpf_map_lookup_elem(r->originals, &out->cookie, &v))
        return errno;
    if (!valid(&v, IPPROTO_TCP))
        return EPROTO;
    memcpy(out->ip, v.addr, 4);
    out->port = ntohs(v.port);
    bpf_map_delete_elem(r->tuples, &key);
    bpf_map_delete_elem(r->originals, &out->cookie);
    return 0;
}

// This value is also the association identity held by the stream worker.
// A connected socket can change its destination without changing its cookie.
// The caller owns both buffers. Only the first 2 KiB travel with a queued
// small packet. The overflow area stays attached to its receive slot.
struct udp_input {
    uint8_t *head, *tail;
    uint8_t peer[4], relay[4];
    uint16_t port, size;
};
_Static_assert(sizeof(struct udp_input) == 32, "Go UDP receive ABI");

int SshoReceiveUDP(int fd, struct udp_input *slots, size_t count, size_t head)
{
    enum { limit = 64 };
    struct mmsghdr messages[limit];
    struct sockaddr_in peers[limit];
    struct iovec buffers[limit][2];
    union {
        struct cmsghdr align;
        char data[CMSG_SPACE(sizeof(struct in_pktinfo))];
    } control[limit];
    if (!count || count > limit || head > 65507)
        return -EINVAL;
    for (size_t i = 0; i < count; ++i) {
        buffers[i][0] = (struct iovec){slots[i].head, head};
        buffers[i][1] = (struct iovec){slots[i].tail, 65507 - head};
        messages[i].msg_hdr = (struct msghdr){
            .msg_name = &peers[i], .msg_namelen = sizeof peers[i],
            .msg_iov = buffers[i], .msg_iovlen = 2,
            .msg_control = control[i].data, .msg_controllen = sizeof control[i].data,
        };
    }
    int n;
    do {
        n = recvmmsg(fd, messages, count, MSG_DONTWAIT, NULL);
    } while (n < 0 && errno == EINTR);
    if (n < 0)
        return -errno;
    for (int i = 0; i < n; ++i) {
        struct msghdr *msg = &messages[i].msg_hdr;
        struct udp_input *out = &slots[i];
        memset(out->relay, 0, sizeof out->relay);
        if (msg->msg_flags & (MSG_TRUNC | MSG_CTRUNC) || peers[i].sin_family != AF_INET)
            continue;
        // Only IP_PKTINFO is enabled on this wildcard socket.
        struct cmsghdr *c = CMSG_FIRSTHDR(msg);
        if (!c || c->cmsg_level != IPPROTO_IP || c->cmsg_type != IP_PKTINFO ||
            c->cmsg_len != CMSG_LEN(sizeof(struct in_pktinfo)))
            continue;
        const struct in_pktinfo *info = (const struct in_pktinfo *)CMSG_DATA(c);
        memcpy(out->relay, &info->ipi_addr, 4);
        memcpy(out->peer, &peers[i].sin_addr, 4);
        out->port = ntohs(peers[i].sin_port);
        out->size = messages[i].msg_len;
    }
    return n;
}

struct udp_binding {
    uint64_t cookie;
    uint8_t ip[4], relay[4];
    uint16_t port;
};

_Static_assert(sizeof(struct udp_binding) == 24, "Go UDP binding ABI");

static int lookup_udp(struct redirect *r, const struct udp_binding *binding, struct udp_route *v)
{
    if (bpf_map_lookup_elem(r->relays, binding->relay, v))
        return errno;
    if (!valid(&v->original, IPPROTO_UDP))
        return EPROTO;
    if (!binding->cookie || binding->cookie != v->cookie ||
        binding->port != ntohs(v->original.port) || memcmp(binding->ip, v->original.addr, 4))
        return EADDRNOTAVAIL;
    return 0;
}

// Input contains the relay address. A zero output cookie rejects the packet.
void SshoBpfBindUDP(struct redirect *r, struct udp_binding *slots, size_t count)
{
    for (size_t i = 0; i < count; ++i) {
        struct udp_route v;
        struct udp_binding *out = &slots[i];
        out->cookie = 0;
        // The wildcard socket can receive external traffic and truncated packets.
        if (out->relay[0] != 127)
            continue;
        if (!bpf_map_lookup_elem(r->relays, out->relay, &v) && valid(&v.original, IPPROTO_UDP)) {
            out->cookie = v.cookie;
            memcpy(out->ip, v.original.addr, 4);
            out->port = ntohs(v.original.port);
        }
    }
}

void SshoBpfCheckUDP(struct redirect *r, const struct udp_binding *slots, size_t count, int32_t *errors)
{
    struct udp_route v;
    for (size_t i = 0; i < count; ++i)
        errors[i] = lookup_udp(r, &slots[i], &v);
}

void SshoBpfReleaseUDP(struct redirect *r, const struct udp_binding *binding)
{
    struct udp_route v;
    if (!lookup_udp(r, binding, &v) && v.original.protocol == IPPROTO_UDP)
        bpf_map_delete_elem(r->relays, binding->relay);
}
