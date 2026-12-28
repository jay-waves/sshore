#include "snappy_frame.hpp"
#include "byte_order.hpp"
#include "mount_protocol.hpp"

#include <crc32c/crc32c.h>
#include <snappy.h>
#include <algorithm>
#include <cstdint>
#include <cstring>

namespace ssho {
namespace {
using namespace std::string_view_literals;
constexpr auto identifier = "\xff\x06\0\0sNaPpY"sv;
constexpr size_t block_size = 64 * 1024;

uint32_t checksum(std::string_view data) {
    return std::rotr(crc32c::Crc32c(data.data(), data.size()), 15) + 0xa282ead8u;
}
void encode_snappy(std::string_view data, std::string &frame, size_t prefix) {
    const auto blocks = (data.size() + block_size - 1) / block_size;
    const auto capacity = prefix + identifier.size() + blocks * 8 + snappy::MaxCompressedLength(data.size());
    frame.resize_and_overwrite(capacity, [&](char *base, size_t) {
        std::memset(base, 0, prefix);
        auto *out = base + prefix;
        std::memcpy(out, identifier.data(), identifier.size());
        out += identifier.size();
        for (auto remaining = data; !remaining.empty();) {
            const auto block = remaining.substr(0, block_size);
            remaining.remove_prefix(block.size());
            size_t size;
            snappy::RawCompress(block.data(), block.size(), out + 8, &size);
            const bool raw = size >= block.size() - block.size() / 8;
            if (raw) size = block.size();
            // Type followed by little-endian 24-bit length including CRC.
            store_uint<std::endian::little>(out, (uint32_t(size + 4) << 8) | uint32_t(raw));
            out += 8 + size;
        }
        // Plain DATA and WRITE use the original bytes. Only materialize raw
        // chunks and compute checksums if the complete frame saves space.
        if (size_t(out - base) - prefix + sizeof(uint32_t) >= data.size())
            return size_t(0);
        auto *chunk = base + prefix + identifier.size();
        while (!data.empty()) {
            const auto block = data.substr(0, block_size);
            data.remove_prefix(block.size());
            const auto header = load_uint<uint32_t, std::endian::little>(chunk);
            if (header & 1) std::memcpy(chunk + 8, block.data(), block.size());
            store_uint<std::endian::little>(chunk + 4, checksum(block));
            chunk += 4 + (header >> 8);
        }
        return size_t(out - base);
    });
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
} // namespace

bool compress_payload(std::string_view data, std::string &wire, size_t prefix) {
    if (data.size() < 1024 || data.size() > transfer_block)
        return false;
    encode_snappy(data, wire, prefix + sizeof(uint32_t));
    if (wire.empty())
        return false;
    store_uint(wire.data() + prefix, uint32_t(data.size()));
    return true;
}

uint32_t decompress_payload(std::string_view wire, std::span<char> output) {
    if (wire.size() < 4)
        return 0;
    const auto size = load_uint<uint32_t>(wire.data());
    if (size <= wire.size() || size > transfer_block || size > output.size())
        return 0;
    return decode_snappy(wire.substr(4), output.first(size)) ? size : 0;
}
} // namespace ssho
