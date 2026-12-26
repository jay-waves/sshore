#include "wire.hpp"
#include <boost/corosio/local_connect_pair.hpp>
#include <array>
#include <cstdlib>
#include <system_error>
#include <thread>
#include <stdexcept>
#ifndef _WIN32
#include <fcntl.h>
#include "unique_fd.hpp"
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
// A synchronous inherited pipe cannot be converted to overlapped I/O.
// Wake a blocked read when the SSH endpoint finishes before stdin closes.
struct pipe_input {
    pipe_end input;
#ifndef _WIN32
    unique_fd wake_read, wake_write;
#endif

    explicit pipe_input(pipe_end pipe) : input(pipe) {
#ifndef _WIN32
        int ends[2];
        if (::pipe2(ends, O_CLOEXEC) < 0)
            throw std::system_error(errno, std::generic_category());
        wake_read = unique_fd(ends[0]);
        wake_write = unique_fd(ends[1]);
#endif
    }

    int read(char *data, int capacity) const {
#ifdef _WIN32
        DWORD n{};
        return ReadFile(input, data, capacity, &n, nullptr) ? static_cast<int>(n) : -1;
#else
        pollfd events[] = {{input, POLLIN, 0}, {wake_read.value, POLLIN, 0}};
        for (;;) {
            int ready = ::poll(events, 2, -1);
            if (ready < 0 && errno == EINTR) continue;
            if (ready < 0 || events[1].revents) return -1;
            auto n = ::read(input, data, capacity);
            if (n < 0 && (errno == EINTR || errno == EAGAIN)) continue;
            return static_cast<int>(n);
        }
#endif
    }

    void stop(std::jthread &reader) noexcept {
        reader.request_stop();
#ifdef _WIN32
        // Cancellation can race the gap between the stop check and ReadFile.
        auto thread = reader.native_handle();
        do {
            CancelSynchronousIo(thread);
        } while (WaitForSingleObject(thread, 10) == WAIT_TIMEOUT);
#else
        wake_write = unique_fd{};
#endif
    }
};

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

void send_input(std::stop_token stop, const pipe_input &input, socket_t fd) {
    std::array<char, 32768> buf;
    while (!stop.stop_requested()) {
        int n = input.read(buf.data(), buf.size());
        if (n <= 0) break;
        for (int pos = 0; pos < n;) {
            int sent = ::send(fd, buf.data() + pos, n - pos, 0);
#ifndef _WIN32
            if (sent < 0 && errno == EINTR) continue;
#endif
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
#ifndef _WIN32
        if (n < 0 && errno == EINTR) continue;
#endif
        if (n <= 0) break;
        if (!write_pipe(output, buf.data(), n)) {
            ::shutdown(fd, 2);
            break;
        }
    }
}
}

int over_pipes(pipe_end input, pipe_end output, const endpoint &run) {
    socket_pair sockets;
    auto fd = sockets.relay.native_handle();
    pipe_input source(input);
    std::jthread reader(send_input, std::cref(source), fd);
    std::jthread writer;
    struct finish {
        socket_t local, relay;
        pipe_input &source;
        std::jthread &reader;
        ~finish() {
            // Unblock send even if the SSH peer stopped consuming stdin.
            ::shutdown(relay, 1);
            ::shutdown(local, 2);
            source.stop(reader);
        }
    } finish{sockets.local.native_handle(), fd, source, reader};
    writer = std::jthread(receive_output, output, fd);
    return run(sockets);
}
} // namespace pty
