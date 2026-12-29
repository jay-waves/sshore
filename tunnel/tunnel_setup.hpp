#pragma once
#include "types.hpp"
#include <format>

namespace ssho {
inline str tunnel_ip(u32 slot) {
    return std::format("127.9.{}.{}", slot >> 8, slot & 255);
}

inline bool valid_target(u32 ip) {
    return ip && ip != 0xffffffffu && (ip >> 16) != 0x7f09 &&
           (ip >> 16) != 0xa9fe && (ip >> 28) != 0xe;
}

inline bool valid_resource(str_view key) {
    return key.size() == 64 && key.find_first_not_of("0123456789abcdef") == key.npos;
}

// A forward request carries only the destination. A capture request carries
// only an opaque lease key and the address to retain across reconnects.
struct tunnel_setup {
    u8 profile{}; // TCP=1, UDP=2, DNS=3, QUIC=4. Zero until the peer sends its request.
    u32 target{};
    str resource;
    u16 slot{};
    bool quic() const { return profile == 4; }
    u8 mask() const { return quic() ? 2 : profile; }
};
}
