#pragma once

#ifdef _WIN32

#include <windows.h>

#include <condition_variable>
#include <cstdint>
#include <deque>
#include <mutex>
#include <thread>
#include <vector>

#include "divert_batch.h"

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
    bool receive_udp(udp_packet *packet);
    void stop();
    DWORD send_udp(size_t lane, const udp_packet &packet, std::span<const uint8_t> payload);

private:
    HANDLE handle_ = INVALID_HANDLE_VALUE;
    void *routes_ = nullptr;
    std::thread pump_;
    std::mutex udp_mutex_;
    std::condition_variable udp_ready_;
    std::deque<udp_packet> udp_queue_;
    bool stopping_ = false;
    bool shutdown_ = false;
};

} // namespace ssho

#endif
