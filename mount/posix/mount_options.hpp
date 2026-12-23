#pragma once
#include <cxxopts.hpp>

namespace ssho {
inline constexpr bool expose_symlinks = true;
inline void add_mount_options(cxxopts::Options &) {}
inline bool mirror_mount(const cxxopts::ParseResult &, bool) { return false; }
} // namespace ssho
