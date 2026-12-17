#pragma once

#include <span>
#include <string>
#include <string_view>

namespace ssho {
std::string encode_snappy(std::string_view data);
bool decode_snappy(std::string_view frame, std::span<char> output);
} // namespace ssho
