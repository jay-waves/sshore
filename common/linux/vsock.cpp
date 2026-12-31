#include "vsock.hpp"
#include "try.hpp"
#include "vsock_offer.hpp"

#include <algorithm>
#include <system_error>
#include <cerrno>
#include <poll.h>
#include <spawn.h>
#include <sys/random.h>
#include <sys/socket.h>
#include <sys/wait.h>
#include <linux/vm_sockets.h>

namespace ssho::vsock {
namespace {
auto linux_error(int code = errno) { return std::unexpected(error_code(code, std::generic_category())); }

expected<void> publish_vm_id() {
    char name[] = "wslinfo", option[] = "--vm-id";
    char *argv[]{name, option, nullptr};
    pid_t pid{};
    int rc = posix_spawnp(&pid, name, nullptr, nullptr, argv, environ);
    if (rc) return linux_error(rc);
    int status{};
    while (waitpid(pid, &status, 0) < 0)
        if (errno != EINTR) return linux_error();
    if (!WIFEXITED(status) || WEXITSTATUS(status)) return unexpected_error(std::errc::protocol_not_supported);
    return {};
}
}

expected<unique_fd> accept_host() {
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
    if (getrandom(&info, sizeof(info), 0) != sizeof(info)) return unexpected_error(std::errc::io_error);
    info.port = addr.svm_port;
    TRY(publish_vm_id());
    if (write(STDOUT_FILENO, &info, sizeof(info)) != sizeof(info))
        return unexpected_error(std::errc::broken_pipe);
    pollfd event{listener.value, POLLIN, 0};
    const int ready = poll(&event, 1, timeout_ms);
    if (ready < 0) return linux_error();
    if (!ready) return unexpected_error(std::errc::timed_out);
    unique_fd peer(accept4(listener.value, raw, &len, SOCK_CLOEXEC));
    if (peer.value < 0) return linux_error();
    listener = {};
    if (addr.svm_cid != VMADDR_CID_HOST) return unexpected_error(std::errc::permission_denied);
    if (send(peer.value, info.guest.data(), info.guest.size(), MSG_NOSIGNAL) != 32)
        return unexpected_error(std::errc::connection_aborted);
    timeval timeout{timeout_ms / 1000, 0};
    if (setsockopt(peer.value, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof(timeout)))
        return linux_error();
    decltype(info.host) proof{};
    if (recv(peer.value, proof.data(), proof.size(), MSG_WAITALL) != 32 || proof != info.host)
        return unexpected_error(std::errc::permission_denied);
    timeout = {};
    if (setsockopt(peer.value, SOL_SOCKET, SO_RCVTIMEO, &timeout, sizeof(timeout)))
        return linux_error();
    return peer;
}
} // namespace ssho::vsock
