#include "mount_protocol.hpp"

#include <array>
#include <vector>

namespace ssho {
namespace {
constexpr uint32_t max_mount_message = 64 * 1024 + 4096;
constexpr uint8_t protocol_version = 1;
enum class message_type : uint8_t { mount = 1, ready = 2, error = 3 };
enum class codec : uint8_t { none = 0, snappy_framed = 1 };

uint32_t read_u32(const unsigned char *p) {
    return (uint32_t(p[0]) << 24) | (uint32_t(p[1]) << 16) |
           (uint32_t(p[2]) << 8) | uint32_t(p[3]);
}
void append_u32(std::vector<unsigned char> &out, uint32_t n) {
    out.push_back(static_cast<unsigned char>(n >> 24));
    out.push_back(static_cast<unsigned char>(n >> 16));
    out.push_back(static_cast<unsigned char>(n >> 8));
    out.push_back(static_cast<unsigned char>(n));
}
void append_string(std::vector<unsigned char> &out, std::string_view s) {
    append_u32(out, static_cast<uint32_t>(s.size()));
    out.insert(out.end(), s.begin(), s.end());
}
bool take_string(std::string_view body, size_t &at, std::string &out) {
    if (body.size() - at < 4) return false;
    const auto size = read_u32(reinterpret_cast<const unsigned char *>(body.data() + at));
    at += 4;
    if (size > body.size() - at) return false;
    out.assign(body.substr(at, size));
    at += size;
    return true;
}
bool read_frame(mount_carrier &carrier, std::string &body) {
    std::array<unsigned char, 4> header{};
    if (!carrier.read_exact(header.data(), header.size())) return false;
    const auto size = read_u32(header.data());
    if (!size || size > max_mount_message) return false;
    body.resize(size);
    return carrier.read_exact(body.data(), body.size());
}
bool write_frame(mount_carrier &carrier, const std::vector<unsigned char> &body) {
    if (body.empty() || body.size() > max_mount_message) return false;
    std::array<unsigned char, 4> header{};
    const auto size = static_cast<uint32_t>(body.size());
    header = {static_cast<unsigned char>(size >> 24), static_cast<unsigned char>(size >> 16),
              static_cast<unsigned char>(size >> 8), static_cast<unsigned char>(size)};
    return carrier.write_all(header.data(), header.size()) &&
           carrier.write_all(body.data(), body.size());
}
bool write_error(mount_carrier &carrier, std::string_view error) {
    std::vector<unsigned char> body{protocol_version, static_cast<uint8_t>(message_type::error), 0, 0,
                                    static_cast<uint8_t>(codec::none)};
    append_string(body, {});
    append_string(body, {});
    append_string(body, {});
    append_string(body, error);
    return write_frame(carrier, body);
}
} // namespace

bool serve_mount_handshake(mount_carrier &carrier, const mount_ready &local,
                           mount_request &request) {
    std::string body;
    if (!read_frame(carrier, body) || body.size() < 5) return false;
    const auto *p = reinterpret_cast<const unsigned char *>(body.data());
    if (p[0] != protocol_version || p[1] != static_cast<uint8_t>(message_type::mount) ||
        (p[2] & ~uint8_t{1}) || p[3] != 0 || p[4] > static_cast<uint8_t>(codec::snappy_framed)) {
        write_error(carrier, "invalid mount handshake");
        return false;
    }
    request.read_only = (p[2] & 1) != 0;
    request.snappy = p[4] == static_cast<uint8_t>(codec::snappy_framed);
    size_t at = 5;
    std::string account, home, peer, error;
    if (!take_string(body, at, account) || !take_string(body, at, home) ||
        !take_string(body, at, peer) || !take_string(body, at, error) || at != body.size() ||
        !account.empty() || !home.empty() || !error.empty()) {
        write_error(carrier, "invalid mount request fields");
        return false;
    }
    request.peer_metadata = std::move(peer);
    if (request.snappy && !local.snappy) {
        write_error(carrier, "unsupported mount compression");
        return false;
    }
    std::vector<unsigned char> ready{protocol_version, static_cast<uint8_t>(message_type::ready),
                                     static_cast<uint8_t>(local.windows_paths ? 2 : 0), 0,
                                     static_cast<uint8_t>(request.snappy ? codec::snappy_framed : codec::none)};
    append_string(ready, local.account);
    append_string(ready, local.home_directory);
    append_string(ready, {});
    append_string(ready, {});
    return write_frame(carrier, ready);
}

bool open_mount_handshake(mount_carrier &carrier, const mount_request &request,
                          mount_ready &ready) {
    std::vector<unsigned char> body{protocol_version, static_cast<uint8_t>(message_type::mount),
                                    static_cast<uint8_t>(request.read_only ? 1 : 0), 0,
                                    static_cast<uint8_t>(request.snappy ? codec::snappy_framed : codec::none)};
    append_string(body, {});
    append_string(body, {});
    append_string(body, request.peer_metadata);
    append_string(body, {});
    if (!write_frame(carrier, body)) return false;

    std::string reply;
    if (!read_frame(carrier, reply) || reply.size() < 5) return false;
    const auto *p = reinterpret_cast<const unsigned char *>(reply.data());
    if (p[0] != protocol_version || p[3] != 0 || p[4] > static_cast<uint8_t>(codec::snappy_framed) ||
        (p[2] & ~uint8_t{2})) return false;
    size_t at = 5;
    std::string peer, error;
    if (!take_string(reply, at, ready.account) || !take_string(reply, at, ready.home_directory) ||
        !take_string(reply, at, peer) || !take_string(reply, at, error) || at != reply.size())
        return false;
    if (p[1] == static_cast<uint8_t>(message_type::error)) return false;
    if (p[1] != static_cast<uint8_t>(message_type::ready) || !peer.empty() || !error.empty()) return false;
    ready.windows_paths = (p[2] & 2) != 0;
    ready.snappy = p[4] == static_cast<uint8_t>(codec::snappy_framed);
    return ready.snappy == request.snappy;
}

} // namespace ssho
