#pragma once

#include "session.hpp"
#include "unique_fd.hpp"
#include <cerrno>
#include <fcntl.h>
#include <signal.h>
#include <sys/event.h>
#include <util.h>

namespace pty {
struct terminal_platform {
    ssho::unique_fd master, slave;

    ssho::result<void> open_terminal(const spawn_options &) {
        int m, s;
        if (::openpty(&m, &s, nullptr, nullptr, nullptr) < 0)
            return std::unexpected(ssho::error_code(errno, std::generic_category()));
        master = ssho::unique_fd(m);
        slave = ssho::unique_fd(s);
        if (::fcntl(m, F_SETFD, FD_CLOEXEC) < 0 || ::fcntl(s, F_SETFD, FD_CLOEXEC) < 0 ||
            ::fcntl(m, F_SETFL, O_NONBLOCK) < 0)
            return std::unexpected(ssho::error_code(errno, std::generic_category()));
        return {};
    }
    static bool make_pipe(int *ends) {
        if (::pipe(ends) < 0) return false;
        if (::fcntl(ends[0], F_SETFD, FD_CLOEXEC) == 0 &&
            ::fcntl(ends[1], F_SETFD, FD_CLOEXEC) == 0) return true;
        const int error = errno;
        ::close(ends[0]);
        ::close(ends[1]);
        errno = error;
        return false;
    }
    int open_slave() { return slave.release(); }
    ssho::result<int> spawn() {
        const auto pid = ::fork();
        if (pid < 0) return std::unexpected(ssho::error_code(errno, std::generic_category()));
        if (pid) slave = ssho::unique_fd{};
        return pid;
    }
    ssho::result<void> after_exit() { return {}; }
    ssho::result<void> finish() { return {}; }
    ssho::result<void> stop(pid_t child) {
        if (child <= 0) return {};
        // The session mutex excludes waitpid until signaling is complete.
        ssho::unique_fd queue(::kqueue());
        if (queue.value >= 0) {
            struct kevent change{}, event{};
            EV_SET(&change, child, EVFILT_PROC, EV_ADD | EV_ONESHOT, NOTE_EXIT, 0, nullptr);
            const timespec timeout{2, 0};
            if (::kevent(queue.value, &change, 1, &event, 1, &timeout) == 1 &&
                !(event.flags & EV_ERROR) && (event.fflags & NOTE_EXIT)) return {};
        }
        if (::kill(child, SIGKILL) < 0 && errno != ESRCH)
            return std::unexpected(ssho::error_code(errno, std::generic_category()));
        return {};
    }
};
} // namespace pty
