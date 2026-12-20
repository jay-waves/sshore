#include "vsock.hpp"
#include "try.hpp"

#include <algorithm>
#include <array>
#include <cstdint>
#include <system_error>
#ifdef _WIN32
#include <hvsocket.h>
#include <rpc.h>
#else
#include <cerrno>
#include <poll.h>
#include <spawn.h>
#include <sys/random.h>
#include <sys/socket.h>
#include <sys/wait.h>
#include <linux/vm_sockets.h>
#endif

namespace ssho::vsock {
namespace {
// Private bootstrap: wslinfo VM GUID plus LF, little-endian port, then two
// independent one-use proofs. Only the acceptor sends its proof first.
struct offer {
    std::uint32_t port;
    std::array<char, 32> guest, host;
};
static_assert(sizeof(offer) == 68);
constexpr int timeout_ms = 10000;

#ifdef _WIN32
auto win_error(int code) { return std::unexpected(error_code(code, std::system_category())); }

result<void> read_startup(HANDLE pipe, char *dst, DWORD count) {
    const auto deadline = GetTickCount64() + timeout_ms;
    while (count) {
        DWORD ready{};
        if (!PeekNamedPipe(pipe, nullptr, 0, nullptr, &ready, nullptr)) return win_error(GetLastError());
        if (!ready) {
            if (GetTickCount64() >= deadline) return std::unexpected(std::make_error_code(std::errc::timed_out));
            Sleep(5);
            continue;
        }
        DWORD n{};
        if (!ReadFile(pipe, dst, (std::min)(count, ready), &n, nullptr)) return win_error(GetLastError());
        if (!n) return std::unexpected(std::make_error_code(std::errc::broken_pipe));
        dst += n;
        count -= n;
    }
    return {};
}
#else
auto linux_error(int code = errno) { return std::unexpected(error_code(code, std::generic_category())); }

result<void> publish_vm_id() {
    char name[] = "wslinfo", option[] = "--vm-id";
    char *argv[]{name, option, nullptr};
    pid_t pid{};
    int rc = posix_spawnp(&pid, name, nullptr, nullptr, argv, environ);
    if (rc) return linux_error(rc);
    int status{};
    while (waitpid(pid, &status, 0) < 0)
        if (errno != EINTR) return linux_error();
    if (!WIFEXITED(status) || WEXITSTATUS(status)) return std::unexpected(std::make_error_code(std::errc::protocol_not_supported));
    return {};
}
#endif
}

#ifdef _WIN32
result<wil::unique_socket> connect_guest(HANDLE startup) {
    unsigned char id[37];
    TRY(read_startup(startup, reinterpret_cast<char *>(id), sizeof(id)));
    SOCKADDR_HV address{};
    address.Family = AF_HYPERV;
    if (id[36] != '\n') return std::unexpected(std::make_error_code(std::errc::protocol_error));
    id[36] = 0;
    if (UuidFromStringA(id, &address.VmId) != RPC_S_OK) return std::unexpected(std::make_error_code(std::errc::protocol_error));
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
    auto set_timeout = [&]() -> result<void> {
        if (setsockopt(peer.get(), SOL_SOCKET, SO_RCVTIMEO, reinterpret_cast<char *>(&timeout), sizeof(timeout)))
            return win_error(WSAGetLastError());
        return {};
    };
    TRY(set_timeout());
    decltype(info.guest) proof{};
    for (int pos = 0; pos < 32;) {
        int n = recv(peer.get(), proof.data() + pos, 32 - pos, 0);
        if (n <= 0) return std::unexpected(std::make_error_code(std::errc::connection_aborted));
        pos += n;
    }
    if (proof != info.guest) return std::unexpected(std::make_error_code(std::errc::permission_denied));
    if (send(peer.get(), info.host.data(), 32, 0) != 32) return std::unexpected(std::make_error_code(std::errc::connection_aborted));
    timeout = 0;
    TRY(set_timeout());
    return peer;
}
#else
result<unique_fd> accept_host() {
    unique_fd listener(socket(AF_VSOCK, SOCK_STREAM | SOCK_CLOEXEC, 0));
    sockaddr_vm addr{};
    addr.svm_family = AF_VSOCK;
    addr.svm_cid = VMADDR_CID_ANY;
    addr.svm_port = VMADDR_PORT_ANY;
    auto raw = reinterpret_cast<sockaddr *>(&addr);
    socklen_t len = sizeof(addr);
    if (listener.value < 0 || bind(listener.value, raw, len) || listen(listener.value, 1) ||
        getsockname(listener.value, raw, &len))
        return linux_error();
    offer info{};
    if (getrandom(&info, sizeof(info), 0) != sizeof(info)) return std::unexpected(std::make_error_code(std::errc::io_error));
    info.port = addr.svm_port;
    TRY(publish_vm_id());
    if (write(STDOUT_FILENO, &info, sizeof(info)) != sizeof(info))
        return std::unexpected(std::make_error_code(std::errc::broken_pipe));
    pollfd event{listener.value, POLLIN, 0};
    const int ready = poll(&event, 1, timeout_ms);
    if (ready < 0) return linux_error();
    if (!ready) return std::unexpected(std::make_error_code(std::errc::timed_out));
    unique_fd peer(accept4(listener.value, raw, &len, SOCK_CLOEXEC));
    if (peer.value < 0) return linux_error();
    listener = {};
    if (addr.svm_cid != VMADDR_CID_HOST) return std::unexpected(std::make_error_code(std::errc::permission_denied));
    if (send(peer.value, info.guest.data(), info.guest.size(), MSG_NOSIGNAL) != 32)
        return std::unexpected(std::make_error_code(std::errc::connection_aborted));
    timeval timeout{timeout_ms / 1000, 0};
    if (setsockopt(peer.value, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof(timeout)))
        return linux_error();
    decltype(info.host) proof{};
    if (recv(peer.value, proof.data(), proof.size(), MSG_WAITALL) != 32 || proof != info.host)
        return std::unexpected(std::make_error_code(std::errc::permission_denied));
    timeout = {};
    if (setsockopt(peer.value, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof(timeout)))
        return linux_error();
    return peer;
}
#endif
} // namespace ssho::vsock
