#pragma once

#include <array>
#include <cstdint>

namespace ssho::vsock {
// Private bootstrap: wslinfo VM GUID plus LF, little-endian port, then two
// independent one-use proofs. Only the acceptor sends its proof first.
struct offer {
    std::uint32_t port;
    std::array<char, 32> guest, host;
};
static_assert(sizeof(offer) == 68);
inline constexpr int timeout_ms = 10000;
} // namespace ssho::vsock
