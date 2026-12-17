#include "divert_batch.h"
#include <array>

int main() {
    // A dropped prefix needs no copy. A UDP gap must remain readable.
    std::array<uint8_t, 8> data{0, 1, 2, 3, 4, 5, 6, 7};
    const auto original = data;
    packet kept[2]{};
    kept[0].length = 2;
    kept[1].length = 4;
    uint32_t offsets[]{1, 3};
    auto run = pack_divert_batch(data.data(), offsets, kept, 6, true);
    if (run.data != data.data() + 1 || run.storage)
        return 1;
    offsets[1] = 4;
    const uint8_t expected[]{1, 2, 4, 5, 6, 7};
    auto mixed = pack_divert_batch(data.data(), offsets, kept, 6, true);
    if (data != original || std::memcmp(mixed.data, expected, sizeof expected))
        return 2;
    auto dropped = pack_divert_batch(data.data(), offsets, kept, 6, false);
    if (dropped.storage || std::memcmp(dropped.data, expected, sizeof expected))
        return 3;

    datagram packets[5]{};
    packets[2].tuple.sport = 53;
    group_datagrams(packets);
    if (packets[0].run != 2 || packets[2].run != 1 || packets[3].run != 2)
        return 4;
    // Empty datagrams need a real header. A later batch uses separate
    // scratch and must preserve both payloads and their interface contexts.
    std::array<uint8_t, 28> empty{};
    std::array<uint8_t, 30> payload{};
    payload[28] = 42;
    payload[29] = 43;
    divert_reply a{{}, empty.data(), 28, 0}, b{{}, payload.data(), 30, 0};
    a.route.tuple = {1, 2, 1234, 53};
    b.route.context.address[0] = 77;
    divert_reply *items[]{&a, &b};
    std::vector<uint8_t> scratch;
    auto one = pack_divert_replies(std::span(items).first(1), scratch, kept);
    if (one.data() != empty.data() || one[21] != 53 || one[25] != 8)
        return 5;
    auto both = pack_divert_replies(items, scratch, kept);
    if (both.size() != 58 || both[56] != 42 || both[57] != 43 || kept[1].address[0] != 77 ||
        kept[1].length != 30 || payload[0] != 0)
        return 6;
    return 0;
}
