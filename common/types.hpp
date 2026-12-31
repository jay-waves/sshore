#pragma once

#include <array>
#include <chrono>
#include <cstdint>
#include <cstddef>
#include <expected>
#include <memory>
#include <optional>
#include <span>
#include <string_view>
#include <unordered_map>
#include <string>
#include <system_error>
#include <vector>

namespace ssho {

using steady_clock = std::chrono::steady_clock;
using ms = std::chrono::milliseconds;

using i8 = std::int8_t;
using i16 = std::int16_t;
using i32 = std::int32_t;
using i64 = std::int64_t;
using usize = std::size_t;
using isize = std::ptrdiff_t;
using u8 = std::uint8_t;
using u16 = std::uint16_t;
using u32 = std::uint32_t;
using u64 = std::uint64_t;
using error_code = std::error_code;

inline auto unexpected_error(std::errc error) {
    return std::unexpected(std::make_error_code(error));
}
using str = std::string;
using str_view = std::string_view;
using wstr = std::wstring;
using wstr_view = std::wstring_view;
using octet = std::byte;
using bytes_view = std::span<const octet>;

template <class T> using opt = std::optional<T>;
template <class T, class E = error_code> using expected = std::expected<T, E>;
template <class T, class D = std::default_delete<T>> using box = std::unique_ptr<T, D>;
template <class T> using arc = std::shared_ptr<T>;
template <class K, class V, class H = std::hash<K>> using hash_map = std::unordered_map<K, V, H>;

template <typename T> using vec = std::vector<T>;

template <typename T, std::size_t N> using arr = std::array<T, N>;

} // namespace ssho
