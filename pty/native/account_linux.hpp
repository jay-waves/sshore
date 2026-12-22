#pragma once

#include "session.hpp"
#include "unique_fd.hpp"
#include <arpa/inet.h>
#include <cerrno>
#include <csignal>
#include <unistd.h>
#include <spawn.h>
#include <sys/socket.h>
#include <sys/wait.h>

namespace pty {
// The account daemon owns the PTY. These SSH channels carry only the
// existing service protocol and loopback streams to that daemon.
class account_channel final : public session {
    ssho::unique_fd fd;
    pid_t pid{-1};
    bool eof{};
    static auto failure() { return std::unexpected(ssho::error_code(errno, std::generic_category())); }
    static auto unsupported() { return std::unexpected(std::make_error_code(std::errc::not_supported)); }
public:
    ~account_channel() override { (void)close(); }

    static ssho::box<session> shell() {
        char program[] = "ssho-shell";
        char *argv[]{program, nullptr};
        return launch(argv);
    }

    static ssho::box<session> service() {
        char program[] = "ssho", command[] = "service";
        char *argv[]{program, command, nullptr};
        return launch(argv);
    }

    static ssho::box<session> launch(char **argv) {
        int pair[2];
        if (socketpair(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0, pair)) return {};
        auto channel = std::make_unique<account_channel>();
        channel->fd = ssho::unique_fd(pair[0]);
        ssho::unique_fd child(pair[1]);
        posix_spawn_file_actions_t actions;
        if (posix_spawn_file_actions_init(&actions)) return {};
        pid_t id{};
        bool ok = !posix_spawn_file_actions_adddup2(&actions, child.value, STDIN_FILENO) &&
                  !posix_spawn_file_actions_adddup2(&actions, child.value, STDOUT_FILENO) &&
                  !posix_spawnp(&id, argv[0], &actions, nullptr, argv, environ);
        posix_spawn_file_actions_destroy(&actions);
        if (!ok) return {};
        channel->pid = id;
        return channel;
    }

    static ssho::box<session> loopback(int port) {
        auto channel = std::make_unique<account_channel>();
        channel->fd = ssho::unique_fd(socket(AF_INET, SOCK_STREAM | SOCK_CLOEXEC, 0));
        sockaddr_in address{};
        address.sin_family = AF_INET;
        address.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
        address.sin_port = htons(static_cast<ssho::u16>(port));
        if (connect(channel->fd.value, reinterpret_cast<sockaddr *>(&address), sizeof(address))) return {};
        return channel;
    }

    ssho::result<read_result> read(std::span<std::byte> buffer) override {
        auto n = recv(fd.value, buffer.data(), buffer.size(), MSG_DONTWAIT);
        if (n < 0) {
            if (errno == EAGAIN || errno == EINTR) return read_result{};
            return failure();
        }
        eof = n == 0;
        return read_result{static_cast<ssho::usize>(n), eof};
    }

    ssho::result<ssho::usize> write(ssho::bytes_view buffer) override {
        auto n = send(fd.value, buffer.data(), buffer.size(), MSG_DONTWAIT | MSG_NOSIGNAL);
        if (n < 0) {
            if (errno == EAGAIN || errno == EINTR) return 0;
            return failure();
        }
        return static_cast<ssho::usize>(n);
    }

    ssho::result<void> close_write() override {
        if (shutdown(fd.value, SHUT_WR) && errno != ENOTCONN) return failure();
        return {};
    }

    ssho::result<wait_result> wait() override {
        wait_result state;
        if (pid < 0) {
            state.exited = eof;
            return state;
        }
        int status{};
        auto result = waitpid(pid, &status, WNOHANG);
        if (result < 0 && errno != EINTR) return failure();
        if (result > 0) {
            pid = -1;
            state.exited = true;
            state.status = WIFEXITED(status) ? WEXITSTATUS(status) : 1;
        }
        return state;
    }

    ssho::result<void> close() override {
        fd = {};
        if (pid > 0) {
            kill(pid, SIGKILL);
            while (waitpid(pid, nullptr, 0) < 0 && errno == EINTR) {}
            pid = -1;
        }
        return {};
    }
    ssho::result<void> resize(size) override { return unsupported(); }
    ssho::result<void> signal(ssho::str_view) override { return unsupported(); }
};
} // namespace pty
