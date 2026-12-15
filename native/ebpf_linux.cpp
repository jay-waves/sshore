#include "datagram.h"
#include <algorithm>
#include <span>
#include <new>
#include <thread>
#include <utility>
#include <sched.h>
#include <stdint.h>
#include <sys/socket.h>
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include "redirect.h"

extern "C" {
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

}

struct redirect {
    struct bpf_object *object;
    struct bpf_link *links[4];
    int destinations, tuples, relays, originals;
};

namespace {
struct Socket {
    int fd;
    ~Socket() { if (fd >= 0) close(fd); }
    int release() { return std::exchange(fd, -1); }
};

int listenPair(uint16_t port, int *fds)
{
    Socket tcp{socket(AF_INET, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0)};
    if (tcp.fd < 0)
        return errno;
    sockaddr_in addr{};
    addr.sin_family = AF_INET;
    addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    addr.sin_port = htons(port);
    auto sa = reinterpret_cast<sockaddr *>(&addr);
    socklen_t length = sizeof addr;
    int enable = 1;
    if (setsockopt(tcp.fd, SOL_SOCKET, SO_REUSEADDR, &enable, sizeof enable) ||
        bind(tcp.fd, sa, length) || listen(tcp.fd, SOMAXCONN) ||
        getsockname(tcp.fd, sa, &length))
        return errno;

    // Each UDP relay uses its own 127/8 address on the same port. Check
    // IP_PKTINFO before looking up a wildcard socket's destination.
    Socket udp{socket(AF_INET, SOCK_DGRAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0)};
    addr.sin_addr.s_addr = INADDR_ANY;
    if (udp.fd < 0 || setsockopt(udp.fd, IPPROTO_IP, IP_PKTINFO, &enable, sizeof enable) ||
        bind(udp.fd, sa, length))
        return errno;
    fds[0] = tcp.release();
    fds[1] = udp.release();
    return 0;
}
} // namespace

extern "C" int SshoListenPair(const char *target, uint16_t port, int *fds) try
{
    if (!target || !*target)
        return listenPair(port, fds);
    // Never switch the namespace of a thread owned by the Go scheduler.
    Socket ns{open(target, O_RDONLY | O_CLOEXEC)};
    if (ns.fd < 0)
        return errno;
    int result;
    std::thread([&] {
        result = setns(ns.fd, CLONE_NEWNET) ? errno : listenPair(port, fds);
    }).join();
    return result;
} catch (const std::system_error &e) {
    return e.code().value();
} catch (const std::bad_alloc &) {
    return ENOMEM;
}

extern "C" void SshoBpfClose(struct redirect *r)
{
    for (size_t i = 0; i < sizeof r->links / sizeof r->links[0]; i++)
        bpf_link__destroy(r->links[i]);
    bpf_object__close(r->object);
    delete r;
}

extern "C" int SshoBpfOpen(const char *path, uint16_t port, struct redirect **out)
{
    int error, cfg;
    uint32_t key = 0;
    config_value config{htonl(INADDR_LOOPBACK), htons(port)};
    bpf_program *prog = nullptr;
    int fd = open(path, O_DIRECTORY | O_CLOEXEC);
    if (fd < 0)
        return errno;
    auto r = new (std::nothrow) redirect{};
    if (!r) {
        close(fd);
        return ENOMEM;
    }
    r->object = bpf_object__open_mem(program_start, program_end - program_start, nullptr);
    if (!r->object || bpf_object__load(r->object))
        goto fail;

    cfg = bpf_object__find_map_fd_by_name(r->object, "config_map");
    if (bpf_map_update_elem(cfg, &key, &config, 0))
        goto fail;
    r->destinations = bpf_object__find_map_fd_by_name(r->object, "dest4");
    r->tuples = bpf_object__find_map_fd_by_name(r->object, "tuple_map");
    r->relays = bpf_object__find_map_fd_by_name(r->object, "udp_relay_map");
    r->originals = bpf_object__find_map_fd_by_name(r->object, "original_map");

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

extern "C" int SshoBpfUpdate(struct redirect *r, const uint8_t *ip, uint8_t proto, int enable)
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

extern "C" int SshoBpfResolve(struct redirect *r, const uint8_t *ip, uint16_t peer_port, struct route *out)
{
    tuple_key key{};
    key.port = htons(peer_port);
    key.family = AF_INET;
    key.protocol = IPPROTO_TCP;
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

// A socket may reconnect without changing its cookie. The complete identity
// is checked on receive, before each batch send and at release.
struct Binding {
    uint64_t cookie;
    uint8_t ip[4], relay[4];
    uint16_t port;
    bool operator==(const Binding &) const = default;
};

struct UdpKey {
    Binding binding;
    uint8_t peer[4];
    uint16_t source;
    bool operator==(const UdpKey &) const = default;
};

struct Input {
    uint8_t *head, *tail;
    UdpKey key;
    uint32_t size, run;
};

using UdpReply = Reply<UdpKey>;
static_assert(sizeof(Binding) == 24 && sizeof(UdpKey) == 32);
static_assert(sizeof(Input) == 56 && sizeof(UdpReply) == 48);

struct Message {
    sockaddr_in address;
    alignas(cmsghdr) unsigned char control[CMSG_SPACE(sizeof(in_pktinfo))];
    iovec buffers[2];

    msghdr header(size_t parts)
    {
        return {&address, sizeof address, buffers, parts, control, sizeof control, 0};
    }
};

extern "C" int SshoReceiveBatch(int fd, Input *slots, size_t count, size_t head)
{
    if (!count || count > udpBatchLimit || head > udpPayloadLimit)
        return -EINVAL;
    mmsghdr messages[udpBatchLimit];
    Message storage[udpBatchLimit];
    for (size_t i = 0; i < count; ++i) {
        auto &m = storage[i];
        m.buffers[0] = {slots[i].head, head};
        m.buffers[1] = {slots[i].tail, udpPayloadLimit - head};
        messages[i].msg_hdr = m.header(2);
    }
    int n;
    do {
        n = recvmmsg(fd, messages, count, MSG_DONTWAIT, nullptr);
    } while (n < 0 && errno == EINTR);
    if (n < 0)
        return -errno;
    for (int i = 0; i < n; ++i) {
        auto &out = slots[i];
        out.key = {};
        auto &msg = messages[i].msg_hdr;
        auto &peer = storage[i].address;
        if (msg.msg_flags & (MSG_TRUNC | MSG_CTRUNC) || peer.sin_family != AF_INET)
            continue;
        auto c = CMSG_FIRSTHDR(&msg);
        if (!c || c->cmsg_level != IPPROTO_IP || c->cmsg_type != IP_PKTINFO ||
            c->cmsg_len != CMSG_LEN(sizeof(in_pktinfo)))
            continue;
        auto info = reinterpret_cast<const in_pktinfo *>(CMSG_DATA(c));
        memcpy(out.key.binding.relay, &info->ipi_addr, 4);
        memcpy(out.key.peer, &peer.sin_addr, 4);
        out.key.source = ntohs(peer.sin_port);
        out.size = messages[i].msg_len;
    }
    return n;
}

static int resolveUDP(redirect *r, Binding &b, udp_route &v)
{
    if (b.relay[0] != 127)
        return EADDRNOTAVAIL;
    if (bpf_map_lookup_elem(r->relays, b.relay, &v))
        return errno;
    if (!v.cookie || !valid(&v.original, IPPROTO_UDP))
        return EPROTO;
    b.cookie = v.cookie;
    memcpy(b.ip, v.original.addr, 4);
    b.port = ntohs(v.original.port);
    return 0;
}

extern "C" void SshoBpfRouteUDP(redirect *r, Input *slots, size_t count)
{
    Input *first = nullptr;
    udp_route v;
    for (auto &slot : std::span(slots, count)) {
        auto &b = slot.key.binding;
        if (resolveUDP(r, b, v))
            b.cookie = 0;
        if (first && slot.key == first->key)
            ++first->run;
        else {
            first = &slot;
            first->run = 1;
        }
    }
}

static int validateUDP(redirect *r, const Binding &expected, udp_route &v)
{
    auto actual = expected;
    if (int err = resolveUDP(r, actual, v))
        return err;
    return actual == expected ? 0 : EADDRNOTAVAIL;
}

extern "C" void SshoBpfReleaseUDP(redirect *r, const Binding *binding)
{
    // A connected socket still uses its relay after the stream goes idle.
    udp_route v;
    if (!validateUDP(r, *binding, v) && v.original.protocol == IPPROTO_UDP)
        bpf_map_delete_elem(r->relays, binding->relay);
}

// Return the completed prefix in caller order. On backpressure the poller
// resubmits only the suffix, including a fresh identity check for each reply.
extern "C" size_t SshoBpfSendUDP(redirect *r, int fd, UdpReply *const *items, size_t count)
{
    mmsghdr messages[udpBatchLimit];
    Message storage[udpBatchLimit];
    size_t indices[udpBatchLimit];
    size_t n = 0;
    udp_route v;
    count = std::min<size_t>(count, udpBatchLimit);
    for (size_t i = 0; i < count; ++i) {
        auto &reply = *items[i];
        const auto &key = reply.route;
        reply.error = validateUDP(r, key.binding, v);
        if (reply.error)
            continue;
        auto &m = storage[n];
        m.address = {};
        m.address.sin_family = AF_INET;
        m.address.sin_port = htons(key.source);
        memcpy(&m.address.sin_addr, key.peer, 4);
        m.buffers[0] = {reply.data, reply.size};
        auto &msg = messages[n].msg_hdr;
        msg = m.header(1);
        auto c = CMSG_FIRSTHDR(&msg);
        c->cmsg_level = IPPROTO_IP;
        c->cmsg_type = IP_PKTINFO;
        c->cmsg_len = CMSG_LEN(sizeof(in_pktinfo));
        in_pktinfo info{};
        memcpy(&info.ipi_spec_dst, key.binding.relay, 4);
        memcpy(CMSG_DATA(c), &info, sizeof info);
        indices[n++] = i;
    }
    for (size_t i = 0; i < n;) {
        int sent = sendmmsg(fd, messages + i, n - i, MSG_DONTWAIT);
        if (sent > 0)
            i += sent;
        else if (sent < 0 && errno == EAGAIN)
            return indices[i];
        else if (!sent || errno != EINTR)
            items[indices[i++]]->error = sent ? errno : EIO;
    }
    return count;
}
