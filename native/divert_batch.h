#pragma once

#include <compare>
#include <cstdint>
#include <cstring>
#include <memory>
#include <ranges>
#include <span>

// Matches tun.divertPacket. Go copies the routing context for delayed UDP
// replies but never interprets the driver's bitfields or stores native pointers.
struct Packet {
    uint64_t address[10];
    uint32_t length;
    uint32_t rewrite;
};

struct Tuple {
    uint32_t src, dst;
    uint16_t sport, dport;
    auto operator<=>(const Tuple &) const = default;
};

struct Datagram {
    Packet context;
    Tuple tuple;
    uint32_t offset, size, run;
};
static_assert(sizeof(Datagram) == 112);

// The send call borrows data until completion. Preserve the receive buffer
// whenever UDP payloads are still needed by the caller.
struct DivertBatch {
    uint8_t *data;
    std::unique_ptr<uint8_t[]> storage;
};

inline DivertBatch packDivertBatch(uint8_t *data, std::span<const uint32_t> starts,
                                   const Packet *packets, uint32_t total, bool preserve)
{
    DivertBatch batch{data + starts.front(), nullptr};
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
inline void groupDatagrams(std::span<Datagram> packets)
{
    auto sameFlow = [](const Datagram &a, const Datagram &b) {
        return a.tuple == b.tuple;
    };
    for (auto run : packets | std::views::chunk_by(sameFlow))
        run.front().run = static_cast<uint32_t>(run.size());
}
