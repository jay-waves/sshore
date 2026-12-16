#pragma once

#include <array>
#include <cstdint>
#include <string>
#include <system_error>
#include <vector>

namespace ssho {

using u8 = std::uint8_t;
using u16 = std::uint16_t;
using u32 = std::uint32_t;
using u64 = std::uint64_t;
using error_code = std::error_code;
using str = std::string;

template <typename T> using vec = std::vector<T>;

template <typename T, std::size_t N> using arr = std::array<T, N>;

} // namespace ssho
