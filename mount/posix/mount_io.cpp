#include <poll.h>
#include <unistd.h>
#include "mount_io.hpp"
#include <cerrno>
#include <atomic>
#include <chrono>
#include <csignal>
#include <cstdio>
#include <fcntl.h>
#include <system_error>
#include <type_traits>
#include <ios>

namespace ssho {
namespace {
using namespace std::chrono_literals;
using clock_type = std::chrono::steady_clock;
int control = -1;
std::atomic_bool failed{};

template<class Byte>
int transfer(Byte *data, std::uint32_t size, clock_type::time_point expires) {
    constexpr bool writing = std::is_const_v<Byte>;
    const auto requested = size;
    pollfd pipes[]{{writing ? STDOUT_FILENO : STDIN_FILENO, writing ? POLLOUT : POLLIN, 0},
                   {control, 0, 0}};
    while (size && !failed) {
        const auto left = std::chrono::ceil<std::chrono::milliseconds>(expires - clock_type::now());
        if (left <= 0ms)
            break;
        const int ready = poll(pipes, 2, static_cast<int>(left.count()));
        if (ready < 0 && errno == EINTR)
            continue;
        if (ready <= 0 || pipes[1].revents || !(pipes[0].revents & pipes[0].events))
            break;
        ssize_t n;
        if constexpr (writing)
            n = write(STDOUT_FILENO, data, size);
        else
            n = read(STDIN_FILENO, data, size);
        if (n < 0 && (errno == EAGAIN || errno == EINTR))
            continue;
        if (n <= 0)
            break;
        if constexpr (!writing) return static_cast<int>(n);
        data += n;
        size -= static_cast<std::uint32_t>(n);
    }
    if (size && !failed) {
        failed = true;
        if (clock_type::now() >= expires)
            std::fputs("RPC stream timed out\n", stderr);
    }
    return failed ? SSH_ERROR : static_cast<int>(requested);
}
} // namespace

bool mount_stream_failed() { return failed; }

std::jthread start_mount_stream(std::uintptr_t stop_pipe) {
    if (stop_pipe)
        control = static_cast<int>(stop_pipe);
    std::signal(SIGPIPE, SIG_IGN);
    for (int fd : {STDIN_FILENO, STDOUT_FILENO}) {
        const int flags = fcntl(fd, F_GETFL);
        if (flags < 0 || fcntl(fd, F_SETFL, flags | O_NONBLOCK) < 0)
            throw std::system_error(errno, std::generic_category(), "RPC pipe");
    }
    return {};
}

int read_mount_stream(void *data, std::uint32_t size) {
    return transfer(static_cast<char *>(data), size, clock_type::now() + 30s);
}

int write_mount_stream(const void *header, std::uint32_t size, const void *body, std::uint32_t length) {
    const auto expires = clock_type::now() + 30s;
    return transfer(static_cast<const char *>(header), size, expires) >= 0 &&
           transfer(static_cast<const char *>(body), length, expires) >= 0 ? SSH_OK : SSH_ERROR;
}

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
