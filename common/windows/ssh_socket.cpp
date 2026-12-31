#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include <winsock2.h>
#include <stdexcept>
#include "ssh_socket.hpp"
#include "ssh_client.hpp"

namespace ssho {
void initialize_network() {
    static const int status = [] {
        WSADATA data{};
        return WSAStartup(MAKEWORD(2, 2), &data);
    }();
    if (status)
        throw std::runtime_error("winsock initialization failed");
}

bool set_nonblocking(WS_SOCKET_T socket) noexcept {
    u_long mode = 1;
    return ioctlsocket(socket, FIONBIO, &mode) == 0;
}

bool wait_ssh(ssh_session session, bool write, int timeout) {
    WSAPOLLFD p{wolfSSH_get_fd(session), short(write ? POLLOUT : POLLIN), 0};
    return WSAPoll(&p, 1, timeout) > 0;
}
} // namespace ssho
