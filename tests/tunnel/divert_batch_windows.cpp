#include <doctest/doctest.h>
#include "windows/divert_batch.h"
#include <array>

TEST_CASE("tunnel-divert-batch: packet gaps preserve UDP data") {
    // A dropped prefix needs no copy. A UDP gap must remain readable.
    std::array<uint8_t, 8> data{0, 1, 2, 3, 4, 5, 6, 7};
    const auto original = data;
    packet kept[2]{};
    kept[0].length = 2;
    kept[1].length = 4;
    uint32_t offsets[]{1, 3};
    auto run = pack_divert_batch(data.data(), offsets, kept, 6, true);
    REQUIRE(run.data == data.data() + 1);
    REQUIRE_FALSE(run.storage);
    offsets[1] = 4;
    const uint8_t expected[]{1, 2, 4, 5, 6, 7};
    auto mixed = pack_divert_batch(data.data(), offsets, kept, 6, true);
    REQUIRE(data == original);
    REQUIRE_FALSE(std::memcmp(mixed.data, expected, sizeof expected));
    auto dropped = pack_divert_batch(data.data(), offsets, kept, 6, false);
    REQUIRE_FALSE(dropped.storage);
    REQUIRE_FALSE(std::memcmp(dropped.data, expected, sizeof expected));
}

TEST_CASE("tunnel-divert-batch: replies preserve headers, payloads and interfaces") {
    packet kept[2]{};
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
    REQUIRE(one.size() == empty.size());
    REQUIRE(one.data() == empty.data());
    REQUIRE(one[21] == 53);
    REQUIRE(one[25] == 8);
    auto both = pack_divert_replies(items, scratch, kept);
    REQUIRE(both.size() == 58);
    REQUIRE(both[56] == 42);
    REQUIRE(both[57] == 43);
    REQUIRE(kept[1].address[0] == 77);
    REQUIRE(kept[1].length == 30);
    REQUIRE(payload[0] == 0);
    scratch.clear();
    auto single = pack_divert_replies(std::span(items).last(1), scratch, kept);
    REQUIRE(single.data() == payload.data());
    REQUIRE(single.size() == udpReplyHeader + 2);
    CHECK(single[udpReplyHeader] == 42);
    CHECK(single[udpReplyHeader + 1] == 43);
    CHECK(scratch.empty());
}
