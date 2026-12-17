#include "snappy_frame.hpp"
#include "byte_order.hpp"

#include <crc32c/crc32c.h>
#include <snappy.h>
#include <algorithm>
#include <cstdint>

namespace ssho {
namespace {
using namespace std::string_view_literals;
constexpr auto identifier = "\xff\x06\0\0sNaPpY"sv;
constexpr size_t block_size = 64 * 1024;

uint32_t checksum(std::string_view data) {
    return std::rotr(crc32c::Crc32c(data.data(), data.size()), 15) + 0xa282ead8u;
}
} // namespace

std::string encode_snappy(std::string_view data) {
    std::string frame(identifier), compressed;
    while (!data.empty()) {
        const auto block = data.substr(0, block_size);
        data.remove_prefix(block.size());
        snappy::Compress(block.data(), block.size(), &compressed);
        const bool raw = compressed.size() >= block.size() - block.size() / 8;
        const auto payload = raw ? block : std::string_view(compressed);
        // One type byte followed by a little-endian 24-bit length including CRC.
        char header[8];
        const auto length = static_cast<uint32_t>(payload.size() + 4);
        store_uint<std::endian::little>(header, (length << 8) | uint32_t(raw));
        store_uint<std::endian::little>(header + 4, checksum(block));
        frame.append(header, sizeof(header));
        frame.append(payload);
    }
    return frame;
}

bool decode_snappy(std::string_view frame, std::span<char> output) {
    if (!frame.starts_with(identifier))
        return false;
    frame.remove_prefix(identifier.size());
    while (!frame.empty()) {
        if (frame.size() < 4)
            return false;
        const auto header = load_uint<uint32_t, std::endian::little>(frame.data());
        const auto type = header & 0xff;
        const auto length = header >> 8;
        frame.remove_prefix(4);
        if (length > frame.size())
            return false;
        auto chunk = frame.substr(0, length);
        frame.remove_prefix(length);
        if (type == 0xff && chunk != identifier.substr(4))
            return false;
        if (type >= 0x80)
            continue;
        if (type > 1 || length < 4)
            return false;
        const auto crc = load_uint<uint32_t, std::endian::little>(chunk.data());
        chunk.remove_prefix(4);
        size_t size = chunk.size();
        if (type == 0 && !snappy::GetUncompressedLength(chunk.data(), chunk.size(), &size))
            return false;
        if (size > block_size || size > output.size())
            return false;
        if (type == 1)
            std::ranges::copy(chunk, output.begin());
        else if (!snappy::RawUncompress(chunk.data(), chunk.size(), output.data()))
            return false;
        if (checksum({output.data(), size}) != crc)
            return false;
        output = output.subspan(size);
    }
    return output.empty();
}
} // namespace ssho
