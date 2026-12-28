#pragma once

#include <windows.h>

#include <cstdint>
#include <vector>

#include "divert.hpp"

namespace ssho {

class divert_tcp final {
public:
    struct udp_packet {
        datagram route{};
        std::vector<uint8_t> payload;
    };

    divert_tcp(uint32_t virtual_ip, uint16_t relay_port, uint8_t protocols);
    ~divert_tcp();

    divert_tcp(const divert_tcp &) = delete;
    divert_tcp &operator=(const divert_tcp &) = delete;

    uint16_t claim(uint16_t reflected_port);
    void finish(uint16_t reflected_port);
    task<results<UINT>> receive(csio::win_object_handle &event, std::span<uint8_t> data,
                                datagram *packets);
    DWORD send_udp(size_t lane, const udp_packet &packet, std::span<const uint8_t> payload);

private:
    HANDLE handle_ = INVALID_HANDLE_VALUE;
    divert::routes *routes_ = nullptr;
};

} // namespace ssho
