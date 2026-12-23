#pragma once
#include <cxxopts.hpp>

namespace ssho {
inline constexpr bool expose_symlinks = false;
inline void add_mount_options(cxxopts::Options &options) {
    options.add_options()("mirror", "Expose the remote subtree under its full path");
}
inline bool mirror_mount(const cxxopts::ParseResult &args, bool automatic) {
    return automatic || args["mirror"].as<bool>();
}
} // namespace ssho
