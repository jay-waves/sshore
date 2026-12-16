#pragma once

#include "datagram.h"
#include <compare>
#include <cstdint>
#include <cstring>
#include <memory>
#include <ranges>
#include <span>
#include <vector>

// Matches tun.divertPacket. Go copies the routing context for delayed UDP
// replies but never interprets the driver's bitfields or stores native pointers.
struct packet {
    uint64_t address[10];
    uint32_t length;
    uint32_t rewrite;
};

struct tuple {
    uint32_t src, dst;
    uint16_t sport, dport;
    auto operator<=>(const tuple &) const = default;
};

struct datagram {
    packet context;
    tuple tuple;
    uint32_t offset, size, run;
};
static_assert(sizeof(datagram) == 112);

// The send call borrows data until completion. Preserve the receive buffer
// whenever UDP payloads are still needed by the caller.
struct divert_batch {
    uint8_t *data;
    std::unique_ptr<uint8_t[]> storage;
};

inline divert_batch pack_divert_batch(uint8_t *data, std::span<const uint32_t> starts,
                                      const packet *packets, uint32_t total, bool preserve) {
    divert_batch batch{data + starts.front(), nullptr};
    if (starts.back() + packets[starts.size() - 1].length - starts.front() == total)
        return batch;
    if (preserve) {
        batch.storage = std::make_unique_for_overwrite<uint8_t[]>(total);
        batch.data = batch.storage.get();
    }
    auto dst = batch.data;
    for (size_t i = 0; i < starts.size(); ++i) {
        auto src = data + starts[i];
        if (src != dst)
            std::memmove(dst, src, packets[i].length);
        dst += packets[i].length;
    }
    return batch;
}

// Keep receive order. Only the first descriptor of each run carries its length.
inline void group_datagrams(std::span<datagram> packets) {
    auto sameFlow = [](const datagram &a, const datagram &b) { return a.tuple == b.tuple; };
    for (auto run : packets | std::views::chunk_by(sameFlow))
        run.front().run = static_cast<uint32_t>(run.size());
}

using divert_reply = reply<datagram>;
static_assert(sizeof(divert_reply) == 128);

inline void put(uint8_t *p, uint16_t value) {
    p[0] = uint8_t(value >> 8);
    p[1] = uint8_t(value);
}

inline void rewrite(uint8_t *ip, unsigned off, const tuple &t) {
    std::memcpy(ip + 12, &t.src, 4);
    std::memcpy(ip + 16, &t.dst, 4);
    put(ip + off, t.sport);
    put(ip + off + 2, t.dport);
}

inline std::span<uint8_t> pack_divert_replies(std::span<divert_reply *const> requests,
                                              std::vector<uint8_t> &scratch, packet *packets) {
    constexpr unsigned header = 28;
    size_t bytes = 0;
    for (auto r : requests) {
        if (r->size < header || r->size > udpPayloadLimit + header)
            return {};
        bytes += r->size;
    }
    // WinDivert requires contiguous packets. A single reply already has
    // room for its headers in the caller's buffer.
    auto data = requests.front()->data;
    if (requests.size() > 1) {
        if (scratch.size() < bytes)
            scratch.resize(bytes);
        data = scratch.data();
    }
    auto p = data;
    size_t i = 0;
    for (auto r : requests) {
        if (requests.size() > 1)
            std::memcpy(p + header, r->data + header, r->size - header);
        std::memset(p, 0, header);
        p[0] = 0x45;
        p[8] = 64;
        p[9] = 17;
        put(p + 2, uint16_t(r->size));
        put(p + 24, uint16_t(r->size - 20));
        const auto &t = r->route.tuple;
        rewrite(p, 20, {t.dst, t.src, t.dport, t.sport});
        packets[i] = r->route.context;
        packets[i].length = r->size;
        packets[i++].rewrite = 1;
        p += r->size;
    }
    return {data, bytes};
}
