#include "divert_batch.h"
#include <array>

int main()
{
    // A dropped prefix needs no copy. A UDP gap must remain readable.
    std::array<uint8_t, 8> data{0, 1, 2, 3, 4, 5, 6, 7};
    const auto original = data;
    Packet kept[2]{};
    kept[0].length = 2;
    kept[1].length = 4;
    uint32_t offsets[]{1, 3};
    auto run = packDivertBatch(data.data(), offsets, kept, 6, true);
    if (run.data != data.data() + 1 || run.storage)
        return 1;
    offsets[1] = 4;
    const uint8_t expected[]{1, 2, 4, 5, 6, 7};
    auto mixed = packDivertBatch(data.data(), offsets, kept, 6, true);
    if (data != original || std::memcmp(mixed.data, expected, sizeof expected))
        return 2;
    auto dropped = packDivertBatch(data.data(), offsets, kept, 6, false);
    if (dropped.storage || std::memcmp(dropped.data, expected, sizeof expected))
        return 3;

    Datagram packets[5]{};
    packets[2].tuple.sport = 53;
    groupDatagrams(packets);
    if (packets[0].run != 2 || packets[2].run != 1 || packets[3].run != 2)
        return 4;
    return 0;
}
