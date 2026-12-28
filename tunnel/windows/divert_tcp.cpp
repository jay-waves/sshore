#include "divert_tcp.hpp"

#include <stdexcept>
#include <cstring>
#include <span>
#include <string>
#include <vector>

namespace ssho {
using namespace divert;
namespace {

constexpr uint32_t loopback_ip_word = 0x0100007f;

std::string address_string(uint32_t ip) {
    return std::to_string(ip & 255) + "." + std::to_string((ip >> 8) & 255) + "." +
           std::to_string((ip >> 16) & 255) + "." + std::to_string((ip >> 24) & 255);
}

} // namespace

divert_tcp::divert_tcp(uint32_t virtual_ip, uint16_t relay_port, uint8_t protocols) {
    routes_ = routes_create();
    if (routes_ == nullptr)
        throw std::bad_alloc();
    routes_host(routes_, virtual_ip, relay_port);
    const std::string transport = protocols == 1 ? "tcp" : protocols == 2 ? "udp" : "(tcp or udp)";
    const auto filter = "outbound and loopback and ip and !impostor and " + transport +
                        " and ip.DstAddr == " + address_string(virtual_ip);
    handle_ = divert_open(filter.c_str(), 1);
    if (handle_ == INVALID_HANDLE_VALUE) {
        routes_destroy(routes_);
        routes_ = nullptr;
        throw std::runtime_error("cannot open WinDivert filter (run from an elevated terminal)");
    }
}

divert_tcp::~divert_tcp() {
    divert_close(handle_);
    routes_destroy(routes_);
}

uint16_t divert_tcp::claim(uint16_t reflected_port) {
    return static_cast<uint16_t>(
        routes_claim(routes_, loopback_ip_word, reflected_port, FALSE));
}

void divert_tcp::finish(uint16_t reflected_port) {
    (void)routes_claim(routes_, loopback_ip_word, reflected_port, TRUE);
}

task<results<UINT>> divert_tcp::receive(csio::win_object_handle &event, std::span<uint8_t> data,
                                       datagram *packets) {
    return pump_flows(handle_, event, routes_, data, packets);
}

DWORD divert_tcp::send_udp(size_t lane, const udp_packet &packet,
                           std::span<const uint8_t> payload) {
    if (payload.size() > 65507)
        return ERROR_INVALID_DATA;
    std::vector<uint8_t> data(28 + payload.size());
    std::memcpy(data.data() + 28, payload.data(), payload.size());
    divert_reply reply{packet.route, data.data(), static_cast<uint32_t>(data.size()), 0};
    divert_reply *request[] = {&reply};
    return divert::send_udp(handle_, routes_, lane, request, 1);
}

} // namespace ssho
