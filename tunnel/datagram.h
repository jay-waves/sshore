#pragma once

#include <cstdint>

// The synchronous send borrows the payload until it returns.
template <class Route> struct reply {
    Route route;
    uint8_t *data;
    uint32_t size;
    uint32_t error;
};

inline constexpr unsigned udpBatchLimit = 64;
inline constexpr unsigned udpPayloadLimit = 65507;
