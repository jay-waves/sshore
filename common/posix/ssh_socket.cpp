#include <cerrno>
#include <fcntl.h>
#include <poll.h>
#include "ssh_socket.hpp"
#include "ssh_client.hpp"

namespace ssho {
void initialize_network() {}

bool set_nonblocking(WS_SOCKET_T socket) noexcept {
    const int flags = fcntl(socket, F_GETFL);
    return flags >= 0 && fcntl(socket, F_SETFL, flags | O_NONBLOCK) == 0;
}

bool wait_ssh(ssh_session session, bool write, int timeout) {
    pollfd p{wolfSSH_get_fd(session), short(write ? POLLOUT : POLLIN), 0};
    int rc;
    do { rc = poll(&p, 1, timeout); } while (rc < 0 && errno == EINTR);
    return rc > 0;
}
} // namespace ssho
