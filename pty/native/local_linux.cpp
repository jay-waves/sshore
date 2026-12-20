#include "unique_fd.hpp"
#include "session.hpp"
#include "process_tree.hpp"

#include <cerrno>
#include <cstring>
#include <fcntl.h>
#include <poll.h>
#include <signal.h>
#include <sys/ioctl.h>
#include <sys/types.h>
#include <sys/wait.h>
#include <termios.h>
#include <unistd.h>
#include <utility>
#include <limits.h>
#include <cstdlib>
#include <mutex>
#include <stdexcept>

namespace pty {
using ssho::error_code;
using ssho::result;

error_code last_error() { return {errno, std::generic_category()}; }

using fd = ssho::unique_fd;

struct linux_session final : session {
    ssho::process_tree tree;
    fd master;
    fd slave_control;
    pid_t child{-1};
    std::mutex mutex;
    bool reaped{}, closed{};
    int exit_code{};
    bool write_closed{};

    ~linux_session() override { (void)close(); }
    result<read_result> read(std::span<std::byte> output) override {
        std::lock_guard lock(mutex);
        if (closed || master.value < 0) return read_result{0, true};
        ssize_t n;
        do n = ::read(master.value, output.data(), output.size());
        while (n < 0 && errno == EINTR);
        if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) return read_result{};
        if (n < 0 && errno == EIO) return read_result{0, true};
        if (n < 0) return std::unexpected(last_error());
        return read_result{static_cast<ssho::usize>(n), n == 0};
    }
    result<ssho::usize> write(ssho::bytes_view input) override {
        std::lock_guard lock(mutex);
        if (closed || master.value < 0) return std::unexpected(std::make_error_code(std::errc::broken_pipe));
        ssize_t n;
        do n = ::write(master.value, input.data(), input.size()); while (n < 0 && errno == EINTR);
        if (n < 0) return std::unexpected(last_error());
        return static_cast<ssho::usize>(n);
    }
    result<void> close_write() override {
        std::lock_guard lock(mutex);
        if (closed || master.value < 0) return std::unexpected(std::make_error_code(std::errc::bad_file_descriptor));
        if (write_closed) return {};
        termios terminal{};
        if (::tcgetattr(slave_control.value, &terminal) < 0) return std::unexpected(last_error());
        auto eof = terminal.c_cc[VEOF];
        ssize_t n;
        do n = ::write(master.value, &eof, 1); while (n < 0 && errno == EINTR);
        if (n != 1) return std::unexpected(n < 0 ? last_error() : std::make_error_code(std::errc::io_error));
        write_closed = true;
        return {};
    }
    result<void> resize(size value) override {
        std::lock_guard lock(mutex);
        if (closed || master.value < 0) return std::unexpected(std::make_error_code(std::errc::bad_file_descriptor));
        if (!value.columns || !value.rows || value.columns > 32767 || value.rows > 32767)
            return std::unexpected(std::make_error_code(std::errc::invalid_argument));
        winsize ws{static_cast<unsigned short>(value.rows), static_cast<unsigned short>(value.columns), 0, 0};
        if (::ioctl(master.value, TIOCSWINSZ, &ws) < 0) return std::unexpected(last_error());
        return {};
    }
    result<void> signal(ssho::str_view name) override {
        std::lock_guard lock(mutex);
        if (closed || child <= 0 || reaped) return std::unexpected(std::make_error_code(std::errc::no_such_process));
        int sig = 0;
        if (name == "INT") sig = SIGINT; else if (name == "TERM") sig = SIGTERM;
        else if (name == "HUP") sig = SIGHUP; else if (name == "QUIT") sig = SIGQUIT;
        else if (name == "KILL") sig = SIGKILL; else if (name == "TSTP") sig = SIGTSTP;
        else if (name == "CONT") sig = SIGCONT; else if (name == "WINCH") sig = SIGWINCH;
        else return std::unexpected(std::make_error_code(std::errc::invalid_argument));
        if (::kill(-child, sig) < 0) return std::unexpected(last_error());
        return {};
    }
    result<wait_result> wait() override {
        std::lock_guard lock(mutex);
        if (reaped) return wait_result{true, exit_code};
        int status{};
        pid_t r;
        do r = ::waitpid(child, &status, WNOHANG); while (r < 0 && errno == EINTR);
        if (r == 0) return wait_result{};
        if (r < 0) return std::unexpected(last_error());
        reaped = true;
        exit_code = WIFEXITED(status) ? WEXITSTATUS(status) : 128 + WTERMSIG(status);
        // The leader may exit while descendants remain. Kill the entire
        // delegated subtree and retain the cgroup until close removes it.
        if (auto r = tree.kill(); !r) return std::unexpected(r.error());
        return wait_result{true, exit_code};
    }
    result<void> close() override {
        std::lock_guard lock(mutex);
        if (closed) return {};
        if (auto r = tree.kill(); !r) return r;
        if (!reaped && child > 0) {
            int status; while (::waitpid(child, &status, 0) < 0 && errno == EINTR) {}
            reaped = true;
        }
        master = fd{};
        slave_control = fd{};
        if (auto r = tree.close(); !r) return r;
        closed = true;
        return {};
    }
};

ssho::result<ssho::box<session>> start_local(const spawn_options &options) {
    if (!options.initial_size.columns || !options.initial_size.rows || options.command.empty())
        return std::unexpected(std::make_error_code(std::errc::invalid_argument));
    auto state = std::make_unique<linux_session>();
    if (auto r = state->tree.create(options.delegated_cgroup); !r) return std::unexpected(r.error());
    state->master = fd(::posix_openpt(O_RDWR | O_NOCTTY | O_CLOEXEC | O_NONBLOCK));
    if (state->master.value < 0 || ::grantpt(state->master.value) < 0 || ::unlockpt(state->master.value) < 0)
        return std::unexpected(last_error());
    char slave_name[PATH_MAX];
    if (::ptsname_r(state->master.value, slave_name, sizeof(slave_name)) != 0)
        return std::unexpected(last_error());
    ssho::str slave(slave_name);
    state->slave_control = fd(::open(slave.c_str(), O_RDWR | O_NOCTTY | O_CLOEXEC | O_NONBLOCK));
    if (state->slave_control.value < 0) return std::unexpected(last_error());
    winsize ws{options.initial_size.rows, options.initial_size.columns, 0, 0};
    int exec_pipe[2];
    if (::pipe2(exec_pipe, O_CLOEXEC) < 0) return std::unexpected(last_error());
    fd exec_read(exec_pipe[0]), exec_write(exec_pipe[1]);
    auto child = state->tree.clone_child();
    if (!child) return std::unexpected(child.error());
    if (*child == 0) {
        state->master = fd{};
        exec_read = fd{};
        ::setsid();
        int slavefd = ::open(slave.c_str(), O_RDWR);
        int child_error = 0;
        termios terminal{};
        if (slavefd < 0 || ::tcgetattr(slavefd, &terminal) < 0 ||
            ::ioctl(slavefd, TIOCSCTTY, 0) < 0 || ::ioctl(slavefd, TIOCSWINSZ, &ws) < 0) {
            child_error = errno ? errno : EIO;
            (void)::write(exec_write.value, &child_error, sizeof(child_error));
            _exit(126);
        }
        terminal.c_iflag |= ICRNL | IXON;
        terminal.c_oflag |= OPOST | ONLCR;
        if (::tcsetattr(slavefd, TCSANOW, &terminal) < 0) {
            child_error = errno;
            (void)::write(exec_write.value, &child_error, sizeof(child_error));
            _exit(126);
        }
        for (int i = 0; i != 3; ++i) ::dup2(slavefd, i);
        if (slavefd > 2) ::close(slavefd);
        ::clearenv();
        ::setenv("TERM", options.term.c_str(), 1);
        ::setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", 1);
        ::setenv("HOME", "/", 1);
        ::execl("/bin/sh", "sh", "-lc", options.command.c_str(), static_cast<char *>(nullptr));
        child_error = errno;
        (void)::write(exec_write.value, &child_error, sizeof(child_error));
        _exit(127);
    }
    exec_write = fd{};
    int child_error{};
    ssize_t error_size;
    do error_size = ::read(exec_read.value, &child_error, sizeof(child_error));
    while (error_size < 0 && errno == EINTR);
    state->child = *child;
    if (error_size < 0) return std::unexpected(last_error());
    if (error_size > 0) return std::unexpected(error_code{child_error, std::generic_category()});
    return ssho::box<session>(std::move(state));
}
} // namespace pty
