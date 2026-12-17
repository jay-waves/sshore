#define NOMINMAX
#include "divert_tcp_windows.hpp"

#include "divert_batch.h"

#include <spdlog/spdlog.h>

#include <array>
#include <condition_variable>
#include <cstring>
#include <mutex>
#include <span>
#include <string>
#include <vector>

extern "C" {
HANDLE ssho_divert_open(const char *filter, int16_t priority);
DWORD ssho_divert_pump_flows(HANDLE handle, void *routes, uint8_t *data, size_t capacity,
                             datagram *received, unsigned *count);
DWORD ssho_divert_send_udp(HANDLE handle, void *routes, size_t lane, divert_reply *const *items,
                           size_t count);
BOOL ssho_divert_shutdown(HANDLE handle);
BOOL ssho_divert_close(HANDLE handle);
void *ssho_routes_create();
void ssho_routes_destroy(void *routes);
void ssho_routes_host(void *routes, uint32_t ip, uint16_t relay);
unsigned ssho_routes_claim(void *routes, uint32_t ip, uint16_t port, BOOL finish);
}

namespace ssho {
namespace {

constexpr uint32_t loopback_ip_word = 0x0100007f;
constexpr size_t batch_size = 64;
constexpr size_t max_packet_size = 65575;

std::string address_string(uint32_t ip) {
    return std::to_string(ip & 255) + "." + std::to_string((ip >> 8) & 255) + "." +
           std::to_string((ip >> 16) & 255) + "." + std::to_string((ip >> 24) & 255);
}

} // namespace

divert_tcp::divert_tcp(uint32_t virtual_ip, uint16_t relay_port, uint8_t protocols) {
    routes_ = ssho_routes_create();
    if (routes_ == nullptr)
        throw std::bad_alloc();
    ssho_routes_host(routes_, virtual_ip, relay_port);
    const std::string transport = protocols == 1 ? "tcp" : protocols == 2 ? "udp" : "(tcp or udp)";
    const auto filter = "outbound and loopback and ip and !impostor and " + transport +
                        " and ip.DstAddr == " + address_string(virtual_ip);
    handle_ = ssho_divert_open(filter.c_str(), 1);
    if (handle_ == INVALID_HANDLE_VALUE) {
        ssho_routes_destroy(routes_);
        routes_ = nullptr;
        throw std::runtime_error("cannot open WinDivert filter (run from an elevated terminal)");
    }
    pump_ = std::thread([this] {
        std::vector<uint8_t> data(batch_size * max_packet_size);
        std::array<datagram, batch_size> received{};
        for (;;) {
            unsigned count = 0;
            const DWORD error = ssho_divert_pump_flows(handle_, routes_, data.data(), data.size(),
                                                       received.data(), &count);
            if (error == ERROR_OPERATION_ABORTED || error == ERROR_INVALID_HANDLE)
                return;
            if (error != ERROR_SUCCESS) {
                spdlog::error("WinDivert packet pump failed with Windows error {}", error);
                return;
            }
            if (count != 0) {
                std::lock_guard lock(udp_mutex_);
                for (size_t i = 0; i < count; ++i) {
                    const auto &packet = received[i];
                    udp_packet queued;
                    queued.route = packet;
                    queued.payload.resize(packet.size);
                    std::memcpy(queued.payload.data(), data.data() + packet.offset, packet.size);
                    if (udp_queue_.size() < 4096)
                        udp_queue_.push_back(std::move(queued));
                }
                udp_ready_.notify_all();
            }
        }
    });
}

divert_tcp::~divert_tcp() {
    stop();
    if (pump_.joinable())
        pump_.join();
    if (handle_ != INVALID_HANDLE_VALUE)
        ssho_divert_close(handle_);
    if (routes_ != nullptr)
        ssho_routes_destroy(routes_);
}

void divert_tcp::stop() {
    {
        std::lock_guard lock(udp_mutex_);
        stopping_ = true;
        if (shutdown_)
            return;
        shutdown_ = true;
    }
    udp_ready_.notify_all();
    if (handle_ != INVALID_HANDLE_VALUE)
        ssho_divert_shutdown(handle_);
}

uint16_t divert_tcp::claim(uint16_t reflected_port) {
    return static_cast<uint16_t>(
        ssho_routes_claim(routes_, loopback_ip_word, reflected_port, FALSE));
}

void divert_tcp::finish(uint16_t reflected_port) {
    (void)ssho_routes_claim(routes_, loopback_ip_word, reflected_port, TRUE);
}

bool divert_tcp::receive_udp(udp_packet *packet) {
    std::unique_lock lock(udp_mutex_);
    udp_ready_.wait(lock, [this] { return stopping_ || !udp_queue_.empty(); });
    if (udp_queue_.empty())
        return false;
    *packet = std::move(udp_queue_.front());
    udp_queue_.pop_front();
    return true;
}

DWORD divert_tcp::send_udp(size_t lane, const udp_packet &packet,
                           std::span<const uint8_t> payload) {
    if (payload.size() > 65507)
        return ERROR_INVALID_DATA;
    std::vector<uint8_t> data(28 + payload.size());
    std::memcpy(data.data() + 28, payload.data(), payload.size());
    divert_reply reply{packet.route, data.data(), static_cast<uint32_t>(data.size()), 0};
    divert_reply *request[] = {&reply};
    return ssho_divert_send_udp(handle_, routes_, lane, request, 1);
}

} // namespace ssho
