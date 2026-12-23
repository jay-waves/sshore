#include <poll.h>
#include <unistd.h>
#include "mount_io.hpp"
#include <cerrno>
#include <cstdio>
#include <ios>

namespace ssho {
bool mount_stopped() {
    pollfd input{STDIN_FILENO, POLLIN, 0};
    return poll(&input, 1, 0) > 0;
}

bool stream_stopped(std::uintptr_t stop_pipe) {
    pollfd inputs[]{{STDIN_FILENO, 0, 0}, {stop_pipe ? int(stop_pipe) : -1, 0, 0}};
    return poll(inputs, 2, 0) > 0;
}

int stdin_available() {
    pollfd input{STDIN_FILENO, POLLIN, 0};
    int rc;
    do {
        rc = poll(&input, 1, 0);
    } while (rc < 0 && errno == EINTR);
    return rc;
}

void wait_mount_channel(socket_t fd) {
    pollfd input{fd, POLLIN, 0};
    if (poll(&input, 1, 50) < 0 && errno != EINTR)
        throw std::ios_base::failure("Cannot poll mount channel");
}
} // namespace ssho
