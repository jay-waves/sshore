#pragma once

#include <cstdint>

// Matches the prefix of packetqueue.request. Pointers are borrowed only for
// the synchronous call. No native operation can outlive the stream's buffer.
template <class route> struct reply {
    route route;
    uint8_t *data;
    uint32_t size;
    uint32_t error;
};

inline constexpr unsigned udpBatchLimit = 64;
inline constexpr unsigned udpPayloadLimit = 65507;
