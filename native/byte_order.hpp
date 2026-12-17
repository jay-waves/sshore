#pragma once

#include <bit>
#include <concepts>
#include <cstring>

namespace ssho {
template <std::endian Order, std::unsigned_integral T>
constexpr T byte_order(T value) noexcept {
    if constexpr (Order == std::endian::native)
        return value;
    else
        return std::byteswap(value);
}

// Protocol fields can start at an unaligned offset.
template <std::unsigned_integral T, std::endian Order = std::endian::big>
T load_uint(const void *src) noexcept {
    T value;
    std::memcpy(&value, src, sizeof(value));
    return byte_order<Order>(value);
}

template <std::endian Order = std::endian::big, std::unsigned_integral T>
void store_uint(void *dest, T value) noexcept {
    value = byte_order<Order>(value);
    std::memcpy(dest, &value, sizeof(value));
}
} // namespace ssho
