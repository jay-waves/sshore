#pragma once
#include "tunnel_main.hpp"

namespace ssho {
inline void add_forward_options(cxxopts::Options &) {}
inline opt<int> serve_forward_transport(const tunnel_options &) { return {}; }
} // namespace ssho
