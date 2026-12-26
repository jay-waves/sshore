#include "snappy_frame.hpp"
#include <doctest/doctest.h>
#include <random>

using namespace ssho;

TEST_CASE("mount-snappy: compressed blocks and partial tail respect the read limit") {
    std::string data(2 * 65536 + 23, 'a');
    data.back() = 'z';
    std::string wire;
    REQUIRE(compress_payload(data, wire));
    CHECK(wire.size() < data.size());
    std::string out(data.size(), 0);
    CHECK(decompress_payload(wire, out) == data.size());
    CHECK(out == data);
    CHECK_FALSE(decompress_payload(wire, std::span(out).first(out.size() - 1)));
    wire.back() ^= 1;
    CHECK_FALSE(decompress_payload(wire, out));
    CHECK_FALSE(compress_payload("small", wire));
}

TEST_CASE("mount-snappy: skip incompressible payloads and reuse storage for mixed blocks") {
    std::mt19937 random(42);
    std::string data(65536, 0), wire;
    for (auto &byte : data)
        byte = static_cast<char>(random());
    CHECK_FALSE(compress_payload(data, wire));
    data.append(65536, 'x');
    REQUIRE(compress_payload(data, wire, 13));
    const auto capacity = wire.capacity();
    std::string out(data.size(), 0);
    CHECK(decompress_payload(std::string_view(wire).substr(13), out) == data.size());
    CHECK(out == data);
    CHECK(compress_payload(data, wire, 13));
    CHECK(wire.capacity() == capacity);
    wire[13] = char(0xff);
    CHECK_FALSE(decompress_payload(std::string_view(wire).substr(13), out));
}

TEST_CASE("mount-snappy: reject a corrupt checksum and a truncated block") {
    std::string data(4096, 'x');
    std::string frame;
    REQUIRE(compress_payload(data, frame));
    CHECK_FALSE(decompress_payload(std::string_view(frame).substr(0, frame.size() - 1), data));
    // Decoded length, stream identifier, then the first chunk header.
    constexpr size_t crc = 4 + 10 + 4;
    REQUIRE(frame.size() > crc);
    frame[crc] ^= 1;
    CHECK_FALSE(decompress_payload(frame, data));
}
