#include <stdint.h>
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

static int original(struct redirect *r, uint64_t cookie, int proto, struct original_value *v)
{
    if (bpf_map_lookup_elem(r->originals, &cookie, v))
        return errno;
    if (v->family != AF_INET || !v->port || !v->pid || v->pid > INT32_MAX ||
        (v->protocol != proto && !(proto == IPPROTO_UDP && v->protocol == (IPPROTO_UDP | 0x80))))
        return EPROTO;
    return 0;
}

// A TCP peer is consumed once. UDP uses the per-socket loopback relay.
int SshoBpfResolve(struct redirect *r, const uint8_t *ip, uint16_t peer_port, struct route *out)
{
    struct tuple_key key = {.family = AF_INET, .protocol = IPPROTO_TCP, .port = htons(peer_port)};
    if (peer_port) {
        memcpy(key.addr, ip, 4);
        if (bpf_map_lookup_elem(r->tuples, &key, &out->cookie))
            return errno;
    } else if (bpf_map_lookup_elem(r->relays, ip, &out->cookie))
        return errno;

    struct original_value v;
    int err = original(r, out->cookie, peer_port ? IPPROTO_TCP : IPPROTO_UDP, &v);
    if (err)
        return err;
    memcpy(out->ip, v.addr, 4);
    out->port = ntohs(v.port);
    if (peer_port) {
        bpf_map_delete_elem(r->tuples, &key);
        bpf_map_delete_elem(r->originals, &out->cookie);
    }
    return 0;
}

int SshoBpfReply(struct redirect *r, uint64_t cookie, const uint8_t *ip, uint16_t port)
{
    struct original_value v;
    int err = original(r, cookie, IPPROTO_UDP, &v);
    if (err)
        return err;
    return v.port == htons(port) && !memcmp(v.addr, ip, 4) ? 0 : EADDRNOTAVAIL;
}

void SshoBpfRelease(struct redirect *r, uint64_t cookie, const uint8_t *relay)
{
    // Connected sockets need their connect-hook state for the next association.
    struct original_value v;
    if (!original(r, cookie, IPPROTO_UDP, &v) && v.protocol == IPPROTO_UDP) {
        bpf_map_delete_elem(r->relays, relay);
        bpf_map_delete_elem(r->originals, &cookie);
    }
}
