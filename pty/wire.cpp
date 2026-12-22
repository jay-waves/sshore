#include "wire.hpp"
#include <boost/corosio/local_connect_pair.hpp>
#include <array>
#include <cstdlib>
#include <system_error>
#include <chrono>
#include <thread>
#include <stdexcept>
#ifndef _WIN32
#include <fcntl.h>
#include <poll.h>
#include <unistd.h>
#endif

using namespace ssho;

namespace pty {
str key_path(str_view file) {
    if (auto dir = std::getenv("SSHO_WORKER_KEYS"); dir && *dir)
        return str(dir) + "/" + str(file);
#ifdef _WIN32
    auto home = std::getenv("USERPROFILE");
#else
    auto home = std::getenv("HOME");
#endif
    if (!home || !*home) throw std::runtime_error("missing account home");
    return str(home) + "/.ssh/" + str(file);
}

socket_pair::socket_pair() {
    if (auto ec = boost::corosio::connect_pair(local, relay)) throw std::system_error(ec);
#ifndef _WIN32
    // Corosio adopts POSIX sockets in nonblocking mode. The relay uses
    // synchronous send/recv and libssh controls its own endpoint.
    for (auto fd : {local.native_handle(), relay.native_handle()}) {
        if (fcntl(fd, F_SETFD, FD_CLOEXEC) < 0 ||
            fcntl(fd, F_SETFL, fcntl(fd, F_GETFL) & ~O_NONBLOCK) < 0)
            throw std::system_error(errno, std::generic_category());
    }
#endif
}

namespace {
int read_pipe(pipe_end pipe, char *data, int capacity) {
#ifdef _WIN32
    DWORD ready{}, n{};
    if (!PeekNamedPipe(pipe, nullptr, 0, nullptr, &ready, nullptr)) return -1;
    if (!ready) return 0;
    return ReadFile(pipe, data, capacity, &n, nullptr) ? static_cast<int>(n) : -1;
#else
    pollfd event{pipe, POLLIN, 0};
    if (!::poll(&event, 1, 0)) return 0;
    auto n = ::read(pipe, data, capacity);
    if (n < 0 && errno == EINTR) return 0;
    return n > 0 ? static_cast<int>(n) : -1;
#endif
}

bool write_pipe(pipe_end pipe, const char *data, int size) {
    while (size) {
#ifdef _WIN32
        DWORD n{};
        if (!WriteFile(pipe, data, size, &n, nullptr) || !n) return false;
#else
        auto n = ::write(pipe, data, size);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) return false;
#endif
        data += n;
        size -= static_cast<int>(n);
    }
    return true;
}

void send_input(std::stop_token stop, pipe_end input, socket_t fd) {
    std::array<char, 32768> buf;
    while (!stop.stop_requested()) {
        int n = read_pipe(input, buf.data(), buf.size());
        if (n < 0) break;
        if (!n) {
            std::this_thread::sleep_for(std::chrono::milliseconds(1));
            continue;
        }
        for (int pos = 0; pos < n;) {
            int sent = ::send(fd, buf.data() + pos, n - pos, 0);
            if (sent <= 0) return;
            pos += sent;
        }
    }
    ::shutdown(fd, 1);
}

void receive_output(pipe_end output, socket_t fd) {
    std::array<char, 32768> buf;
    for (;;) {
        int n = ::recv(fd, buf.data(), buf.size(), 0);
        if (n <= 0) break;
        if (!write_pipe(output, buf.data(), n)) {
            ::shutdown(fd, 2);
            break;
        }
    }
}
}

#ifdef _WIN32
int relay_stdio(socket_t fd) {
    std::jthread reader(send_input, GetStdHandle(STD_INPUT_HANDLE), fd);
    receive_output(GetStdHandle(STD_OUTPUT_HANDLE), fd);
    ::shutdown(fd, SD_BOTH);
    return 0;
}
#endif

int over_pipes(pipe_end input, pipe_end output, const endpoint &run) {
    socket_pair sockets;
    auto fd = sockets.relay.native_handle();
    std::jthread reader(send_input, input, fd);
    std::jthread writer(receive_output, output, fd);
    struct finish {
        socket_t fd;
        ~finish() { ::shutdown(fd, 2); }
    } finish{sockets.local.native_handle()};
    return run(sockets.local.native_handle());
}
} // namespace pty
