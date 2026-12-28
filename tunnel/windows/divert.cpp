#include <array>
#include <bitset>
#include <chrono>
#include <span>
#include <unordered_map>
#include <vector>
#define WINDIVERTEXPORT extern
#include <cstdint>
#include <cstring>
#include <windivert.h>

#include "divert.hpp"
#include "types.hpp"

namespace ssho::divert {
static_assert(sizeof(packet) == 88 && sizeof(WINDIVERT_ADDRESS) == sizeof(packet::address));
constexpr UINT batchLimit = udpBatchLimit;
static_assert(batchLimit <= WINDIVERT_BATCH_MAX);

HANDLE divert_open(const char *filter, int16_t priority) {
    return WinDivertOpen(filter, WINDIVERT_LAYER_NETWORK, priority, 0);
}

// WinDivert returns concatenated IP packets and one address per packet.
static constexpr UINT packet_length(const uint8_t *p, UINT remaining) {
    if (remaining < 20)
        return 0;
    UINT length;
    if (p[0] >> 4 == 4) {
        const UINT header = (p[0] & 15) * 4;
        length = (p[2] << 8) | p[3];
        if (header < 20 || length < header)
            return 0;
    } else if (p[0] >> 4 == 6) {
        length = 40 + (p[4] << 8) + p[5];
    } else {
        return 0;
    }
    return length <= remaining ? length : 0;
}

static_assert([] {
    constexpr uint8_t v4[36] = {0x46, 0, 0, 36};
    constexpr uint8_t v6[56] = {0x60, 0, 0, 0, 0, 16};
    constexpr uint8_t invalid[20] = {0x44, 0, 0, 20};
    return packet_length(v4, 36) == 36 && !packet_length(v4, 35) && packet_length(v6, 56) == 56 &&
           !packet_length(v6, 55) && !packet_length(invalid, 20);
}());

static DWORD decode_batch(uint8_t *data, size_t capacity, packet *packets,
                          WINDIVERT_ADDRESS *addresses, UINT size, UINT bytes, UINT *count) {
    if (!bytes || bytes > capacity || !size || size % sizeof(WINDIVERT_ADDRESS) ||
        size > batchLimit * sizeof(WINDIVERT_ADDRESS))
        return ERROR_INVALID_DATA;

    *count = static_cast<UINT>(size / sizeof(WINDIVERT_ADDRESS));
    UINT offset = 0;
    for (UINT i = 0; i < *count; ++i) {
        const UINT length = packet_length(data + offset, bytes - offset);
        if (!length)
            return ERROR_INVALID_DATA;
        offset += length;
        std::memcpy(packets[i].address, &addresses[i], sizeof addresses[i]);
        packets[i].length = length;
        packets[i].rewrite = 0;
    }
    return offset == bytes ? ERROR_SUCCESS : ERROR_INVALID_DATA;
}

static DWORD divert_send(HANDLE handle, uint8_t *data, size_t bytes, const packet *packets,
                           size_t count) {
    if (!bytes || bytes > UINT32_MAX || !count || count > batchLimit)
        return ERROR_INVALID_PARAMETER;
    WINDIVERT_ADDRESS addresses[batchLimit];
    size_t offset = 0;
    for (size_t i = 0; i < count; ++i) {
        const auto &packet = packets[i];
        if (!packet.length || packet.length > bytes - offset)
            return ERROR_INVALID_DATA;
        auto &address = addresses[i];
        std::memcpy(&address, packet.address, sizeof address);
        if (packet.rewrite) {
            address.Outbound = 1;
            if (!WinDivertHelperCalcChecksums(data + offset, packet.length, &address, 0))
                return ERROR_INVALID_DATA;
        }
        offset += packet.length;
    }
    if (offset != bytes)
        return ERROR_INVALID_DATA;
    UINT sent = 0;
    if (!WinDivertSendEx(handle, data, static_cast<UINT>(bytes), &sent, 0, addresses,
                         static_cast<UINT>(count * sizeof(WINDIVERT_ADDRESS)), nullptr))
        return GetLastError();
    return sent == bytes ? ERROR_SUCCESS : ERROR_WRITE_FAULT;
}

BOOL divert_close(HANDLE handle) {
    return WinDivertClose(handle);
}

// The table belongs to the tunnel, not the filter handle. During filter
// replacement the draining and replacement readers share the same mappings.
using namespace std::chrono_literals;
constexpr unsigned firstPort = 49152;
constexpr unsigned flowLimit = 4096;
constexpr uint32_t loopback = 0x0100007f; // IPv4 bytes in memory on amd64

uint16_t port(const uint8_t *p) {
    return uint16_t(p[0] << 8 | p[1]);
}
tuple endpoints(const uint8_t *ip, unsigned off) {
    tuple t{};
    std::memcpy(&t.src, ip + 12, 4);
    std::memcpy(&t.dst, ip + 16, 4);
    t.sport = port(ip + off);
    t.dport = port(ip + off + 2);
    return t;
}

struct flow {
    tuple original;
    uint32_t sequence;
    steady_clock::time_point expires;
    bool claimed;
};

struct tuple_hash {
    size_t operator()(const tuple &t) const noexcept {
        // MSVC indexes buckets with the low bits. IPv4 addresses here are
        // network bytes, so neighboring hosts can differ in the high byte.
        uint64_t v = (uint64_t(t.src) << 32) | t.dst;
        v ^= ((uint64_t(t.sport) << 16) | t.dport) * 0x9e3779b97f4a7c15ULL;
        v = (v ^ (v >> 30)) * 0xbf58476d1ce4e5b9ULL;
        v = (v ^ (v >> 27)) * 0x94d049bb133111ebULL;
        return v ^ (v >> 31);
    }
};

struct routes {
    routes() {
        forward.reserve(flowLimit);
    }

    std::array<std::vector<uint8_t>, 4> replies;
    std::bitset<65536> active;
    std::unordered_map<tuple, uint16_t, tuple_hash> forward;
    // A reflected port is unique across the tunnel. Direct lookup avoids a
    // second tree traversal on replies and on listener accept.
    std::array<flow, 65536 - firstPort> slots{};
    steady_clock::time_point nextSweep{};
    unsigned cursor = 0;
    uint16_t relay = 0;

    flow *find(uint32_t ip, uint16_t p) {
        if (p < firstPort)
            return nullptr;
        auto &f = slots[p - firstPort];
        return f.original.dst == ip && ip ? &f : nullptr;
    }

    void remove(flow &f) {
        forward.erase(f.original);
        f = {};
    }

    bool translate(uint8_t *p, unsigned off, steady_clock::time_point now) {
        const auto t = endpoints(p, off);
        if (t.src == loopback && t.sport == relay) {
            if (auto f = find(t.dst, t.dport); f && f->expires > now) {
                const auto &a = f->original;
                rewrite(p, off, {a.dst, a.src, a.dport, a.sport});
                return true;
            }
        }
        if (!active[t.dst >> 16])
            return false;
        const bool syn = (p[off + 13] & 0x12) == 2;
        uint32_t seq;
        std::memcpy(&seq, p + off + 4, 4);
        auto it = forward.find(t);
        if (it != forward.end() && slots[it->second - firstPort].expires <= now) {
            remove(slots[it->second - firstPort]);
            it = forward.end();
        }
        uint16_t reflected;
        if (it != forward.end()) {
            reflected = it->second;
            if (syn && slots[reflected - firstPort].sequence != seq)
                return false;
        } else {
            if (!syn)
                return false;
            if (forward.size() >= flowLimit) {
                if (now < nextSweep)
                    return false;
                nextSweep = now + 1s;
                for (auto &f : slots)
                    if (f.original.dst && f.expires <= now)
                        remove(f);
                if (forward.size() >= flowLimit)
                    return false;
            }
            do {
                reflected = uint16_t(firstPort + cursor);
                cursor = (cursor + 1) % slots.size();
            } while (reflected == relay || slots[reflected - firstPort].original.dst);
            forward.emplace(t, reflected);
            slots[reflected - firstPort] = {t, seq, now + 2min, false};
        }
        rewrite(p, off, {t.dst, loopback, reflected, relay});
        return true;
    }
};


routes *routes_create() try { return new routes{}; } catch (const std::bad_alloc &) {
    return nullptr;
}

void routes_destroy(routes *r) {
    delete r;
}

void routes_host(routes *r, uint32_t ip, uint16_t relay) {
    r->active[ip >> 16] = relay != 0;
    if (relay)
        r->relay = relay;
    else
        for (auto &f : r->slots)
            if (f.original.dst == ip)
                r->remove(f);
}

unsigned routes_claim(routes *r, uint32_t ip, uint16_t p, BOOL finish) {
    auto f = r->find(ip, p);
    if (!f)
        return 0;
    const auto now = steady_clock::now();
    if (finish) {
        f->expires = now + 2min;
        return 0;
    }
    if (f->claimed || f->expires <= now)
        return 0;
    f->claimed = true;
    f->expires = steady_clock::time_point::max();
    return f->original.dport;
}

// The event and all driver buffers stay alive until the overlapped read completes.
task<results<UINT>> pump_flows(HANDLE handle, csio::win_object_handle &event, routes *r,
                               std::span<uint8_t> storage, datagram *udp) {
    auto *data = storage.data();
    WINDIVERT_ADDRESS addresses[batchLimit];
    UINT size = sizeof addresses;
    OVERLAPPED op{};
    op.hEvent = reinterpret_cast<HANDLE>(event.native_handle());
    DWORD bytes = 0;
    if (!WinDivertRecvEx(handle, data, static_cast<UINT>(storage.size()), nullptr, 0,
                         addresses, &size, &op)) {
        const auto status = GetLastError();
        if (status != ERROR_IO_PENDING)
            co_return {error_code(status, std::system_category()), 0};
        auto [error] = co_await event.wait();
        if (error) {
            CancelIoEx(handle, &op);
            GetOverlappedResult(handle, &op, &bytes, TRUE);
            co_return {error, 0};
        }
    }
    if (!GetOverlappedResult(handle, &op, &bytes, FALSE))
        co_return {error_code(GetLastError(), std::system_category()), 0};
    packet packets[batchLimit];
    std::array<UINT, batchLimit> starts;
    UINT count = 0;
    auto err = decode_batch(data, storage.size(), packets, addresses, size, bytes, &count);
    if (err)
        co_return {error_code(err, std::system_category()), 0};
    UINT offset = 0, kept = 0, total = 0, n = 0;

    const auto now = steady_clock::now();
    for (auto &pkt : std::span(packets, count)) {
        const UINT start = offset;
        auto p = data + start;
        offset += pkt.length;
        const unsigned off = (p[0] & 15) * 4;
        if (p[0] >> 4 == 4 && !(port(p + 6) & 0x3fff)) {
            if (p[9] == 6 && pkt.length >= off + 20) {
                if (!r->translate(p, off, now))
                    continue;
                pkt.rewrite = 1;
            } else if (p[9] == 17 && pkt.length >= off + 8) {
                const UINT length = port(p + off + 4);
                if (length >= 8 && length <= pkt.length - off) {
                    udp[n++] = {pkt, endpoints(p, off), start + off + 8, length - 8};
                    continue;
                }
            }
        }
        starts[kept] = start;
        total += pkt.length;
        packets[kept++] = pkt;
    }
    if (kept) {
        auto batch =
            pack_divert_batch(data, std::span(starts).first(kept), packets, total, n != 0);
        err = divert_send(handle, batch.data, total, packets, kept);
        if (err)
            co_return {error_code(err, std::system_category()), 0};
    }
    co_return {error_code{}, n};
}

DWORD send_udp(HANDLE handle, routes *routes, size_t lane,
                               divert_reply *const *items, size_t count) try {
    if (!count || count > batchLimit || lane >= routes->replies.size())
        return ERROR_INVALID_PARAMETER;
    packet packets[batchLimit];
    auto data = pack_divert_replies(std::span(items, count), routes->replies[lane], packets);
    if (data.empty())
        return ERROR_INVALID_DATA;
    return divert_send(handle, data.data(), data.size(), packets, count);
} catch (const std::bad_alloc &) {
    return ERROR_NOT_ENOUGH_MEMORY;
}

} // namespace ssho::divert
