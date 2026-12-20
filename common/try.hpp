#pragma once

#include <expected>
#include <utility>

#define TRY(...) do { \
    auto ssho_try_result = (__VA_ARGS__); \
    if (!ssho_try_result) return std::unexpected(std::move(ssho_try_result).error()); \
} while (false)

// Like a local declaration, use TRY_VALUE in a block.
#define TRY_VALUE(name, ...) \
    auto ssho_result_##name = (__VA_ARGS__); \
    if (!ssho_result_##name) return std::unexpected(std::move(ssho_result_##name).error()); \
    auto name = *std::move(ssho_result_##name)
