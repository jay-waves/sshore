#pragma once

#include <cstddef>
#include <cstdint>
#include <span>
#include <string>
#include <string_view>

namespace ssho {
// Negotiated DATA/WRITE strings use bit 31 of the wire length for Snappy.
inline constexpr uint32_t snappy_flag = 0x80000000u;
bool compress_payload(std::string_view data, std::string &wire, std::size_t prefix = 0);
uint32_t decompress_payload(std::string_view wire, std::span<char> output);
} // namespace ssho
