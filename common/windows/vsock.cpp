#include "vsock.hpp"
#include "try.hpp"
#include "vsock_offer.hpp"

#include <algorithm>
#include <system_error>
#include "windows/timed_io.hpp"
#include <hvsocket.h>
#include <rpc.h>

namespace ssho::vsock {
namespace {
auto win_error(int code) { return std::unexpected(error_code(code, std::system_category())); }

expected<void> read_startup(HANDLE pipe, char *dst, DWORD count) {
    windows::timed_io io(timeout_ms);
    while (count) {
        TRY_VALUE(n, io.read(pipe, dst, count));
        if (!n) return unexpected_error(std::errc::broken_pipe);
        dst += n;
        count -= n;
    }
    return {};
}
}

expected<wil::unique_socket> connect_guest(HANDLE startup) {
    unsigned char id[37];
    TRY(read_startup(startup, reinterpret_cast<char *>(id), sizeof(id)));
    SOCKADDR_HV address{};
    address.Family = AF_HYPERV;
    if (id[36] != '\n') return unexpected_error(std::errc::protocol_error);
    id[36] = 0;
    if (UuidFromStringA(id, &address.VmId) != RPC_S_OK) return unexpected_error(std::errc::protocol_error);
    offer info{};
    TRY(read_startup(startup, reinterpret_cast<char *>(&info), sizeof(info)));
    address.ServiceId = HV_GUID_VSOCK_TEMPLATE;
    address.ServiceId.Data1 = info.port;
    wil::unique_socket peer(WSASocketW(AF_HYPERV, SOCK_STREAM, HV_PROTOCOL_RAW, nullptr, 0,
                                       WSA_FLAG_OVERLAPPED | WSA_FLAG_NO_HANDLE_INHERIT));
    DWORD timeout = timeout_ms;
    if (!peer || setsockopt(peer.get(), HV_PROTOCOL_RAW, HVSOCKET_CONNECT_TIMEOUT,
                            reinterpret_cast<const char *>(&timeout), sizeof(timeout)) ||
        connect(peer.get(), reinterpret_cast<sockaddr *>(&address), sizeof(address)))
        return win_error(WSAGetLastError());
    auto set_timeout = [&]() -> expected<void> {
        if (setsockopt(peer.get(), SOL_SOCKET, SO_RCVTIMEO, reinterpret_cast<char *>(&timeout), sizeof(timeout)))
            return win_error(WSAGetLastError());
        return {};
    };
    TRY(set_timeout());
    decltype(info.guest) proof{};
    for (int pos = 0; pos < 32;) {
        int n = recv(peer.get(), proof.data() + pos, 32 - pos, 0);
        if (n <= 0) return unexpected_error(std::errc::connection_aborted);
        pos += n;
    }
    if (proof != info.guest) return unexpected_error(std::errc::permission_denied);
    if (send(peer.get(), info.host.data(), 32, 0) != 32) return unexpected_error(std::errc::connection_aborted);
    timeout = 0;
    TRY(set_timeout());
    return peer;
}
} // namespace ssho::vsock
