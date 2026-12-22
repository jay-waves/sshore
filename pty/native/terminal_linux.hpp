#pragma once

#include "session.hpp"
#include "try.hpp"
#include "unique_fd.hpp"
#include <cerrno>
#include <fcntl.h>
#include "process_tree.hpp"
#include <cstdlib>
#include <limits.h>
#include <poll.h>
#include <sys/syscall.h>

namespace pty {
struct terminal_platform {
    ssho::process_tree tree;
    ssho::unique_fd master;
    ssho::str slave;

    ssho::result<void> open_terminal(const spawn_options &options) {
        TRY(tree.create(options.delegated_cgroup));
        master = ssho::unique_fd(::posix_openpt(O_RDWR | O_NOCTTY | O_CLOEXEC | O_NONBLOCK));
        if (master.value < 0 || ::grantpt(master.value) < 0 || ::unlockpt(master.value) < 0)
            return std::unexpected(ssho::error_code(errno, std::generic_category()));
        char slave_name[PATH_MAX];
        if (int err = ::ptsname_r(master.value, slave_name, sizeof(slave_name)))
            return std::unexpected(ssho::error_code{err, std::generic_category()});
        slave = slave_name;
        return {};
    }
    static bool make_pipe(int *ends) { return ::pipe2(ends, O_CLOEXEC) == 0; }
    int open_slave() const { return ::open(slave.c_str(), O_RDWR | O_NOCTTY); }
    ssho::result<int> spawn() { return tree.clone_child(); }
    ssho::result<void> after_exit() { return tree.kill(); }
    ssho::result<void> finish() { return tree.close(); }
    ssho::result<void> stop(pid_t child) {
        if (child > 0) {
            ssho::unique_fd leader(static_cast<int>(::syscall(SYS_pidfd_open, child, 0)));
            if (leader.value >= 0) {
                pollfd exited{leader.value, POLLIN, 0};
                ::poll(&exited, 1, 2000);
            }
        }
        return tree.kill();
    }
};
} // namespace pty
