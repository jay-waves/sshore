#include "unique_fd.hpp"
#include "session.hpp"
#include "process_tree.hpp"
#include "process.hpp"

#include <cerrno>
#include <cstring>
#include <fcntl.h>
#include <algorithm>
#include <signal.h>
#include <pwd.h>
#include <filesystem>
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

using namespace ssho;

namespace pty {

error_code last_error() { return {errno, std::generic_category()}; }

using fd = unique_fd;

namespace {
struct signal_mapping {
    str_view name;
    int number;
};

constexpr signal_mapping signals[] = {
    {"ABRT", SIGABRT}, {"ALRM", SIGALRM}, {"FPE", SIGFPE}, {"HUP", SIGHUP},
    {"ILL", SIGILL}, {"INT", SIGINT}, {"KILL", SIGKILL}, {"PIPE", SIGPIPE},
    {"QUIT", SIGQUIT}, {"SEGV", SIGSEGV}, {"TERM", SIGTERM}, {"USR1", SIGUSR1},
    {"USR2", SIGUSR2}, {"TSTP", SIGTSTP}, {"CONT", SIGCONT}, {"WINCH", SIGWINCH},
};
}

struct linux_session final : session {
    process_tree tree;
    fd master;
    pid_t child{-1};
    std::mutex mutex;
    bool reaped{}, closed{};
    wait_result outcome{};
    bool write_closed{};

    ~linux_session() override { (void)close(); }
    str foreground_name() override {
        std::lock_guard lock(mutex);
        if (closed || reaped) return {};
        const auto group = ::tcgetpgrp(master.value);
        if (group <= 0 || group == child) return {};
        return process::process_name(static_cast<u32>(group)).value_or("");
    }
    result<read_result> read(std::span<std::byte> output) override {
        std::lock_guard lock(mutex);
        if (closed || master.value < 0) return read_result{0, true};
        ssize_t n;
        do n = ::read(master.value, output.data(), output.size());
        while (n < 0 && errno == EINTR);
        if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) return read_result{};
        if (n < 0 && errno == EIO) return read_result{0, true};
        if (n < 0) return std::unexpected(last_error());
        return read_result{static_cast<usize>(n), n == 0};
    }
    result<usize> write(bytes_view input) override {
        std::lock_guard lock(mutex);
        if (closed || write_closed || master.value < 0)
            return std::unexpected(std::make_error_code(std::errc::broken_pipe));
        ssize_t n;
        do n = ::write(master.value, input.data(), input.size()); while (n < 0 && errno == EINTR);
        if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) return 0;
        if (n < 0) return std::unexpected(last_error());
        return static_cast<usize>(n);
    }
    result<void> close_write() override {
        std::lock_guard lock(mutex);
        if (closed || master.value < 0) return std::unexpected(std::make_error_code(std::errc::bad_file_descriptor));
        if (write_closed) return {};
        termios terminal{};
        if (::tcgetattr(master.value, &terminal) < 0) return std::unexpected(last_error());
        if (!(terminal.c_lflag & ICANON) || terminal.c_cc[VEOF] == _POSIX_VDISABLE) {
            write_closed = true;
            return {};
        }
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
        if (!value.valid())
            return std::unexpected(std::make_error_code(std::errc::invalid_argument));
        winsize ws{static_cast<unsigned short>(value.rows), static_cast<unsigned short>(value.columns), 0, 0};
        if (::ioctl(master.value, TIOCSWINSZ, &ws) < 0) return std::unexpected(last_error());
        return {};
    }
    result<void> signal(str_view name) override {
        std::lock_guard lock(mutex);
        if (closed || child <= 0 || reaped) return std::unexpected(std::make_error_code(std::errc::no_such_process));
        const auto mapping = std::ranges::find(signals, name, &signal_mapping::name);
        if (mapping == std::end(signals))
            return std::unexpected(std::make_error_code(std::errc::invalid_argument));
        const pid_t group = ::tcgetpgrp(master.value);
        if (group < 0) return std::unexpected(last_error());
        if (group <= 1) return std::unexpected(std::make_error_code(std::errc::no_such_process));
        if (::kill(-group, mapping->number) < 0) return std::unexpected(last_error());
        return {};
    }
    result<wait_result> wait() override {
        std::lock_guard lock(mutex);
        if (reaped) return outcome;
        int status{};
        pid_t r;
        do r = ::waitpid(child, &status, WNOHANG); while (r < 0 && errno == EINTR);
        if (r == 0) return wait_result{};
        if (r < 0) return std::unexpected(last_error());
        reaped = true;
        outcome.exited = true;
        if (WIFEXITED(status)) {
            outcome.status = WEXITSTATUS(status);
        } else {
            const int number = WTERMSIG(status);
            const auto mapping = std::ranges::find(signals, number, &signal_mapping::number);
            if (mapping != std::end(signals)) outcome.signal = mapping->name;
            outcome.status = 128 + number;
        }
        // The leader may exit while descendants remain. Kill the entire
        // delegated subtree and retain the cgroup until close removes it.
        if (auto r = tree.kill(); !r) return std::unexpected(r.error());
        return outcome;
    }
    result<void> close() override {
        std::lock_guard lock(mutex);
        if (closed) return {};
        if (auto r = tree.kill(); !r) return r;
        if (!reaped && child > 0) {
            pid_t waited;
            do waited = ::waitpid(child, nullptr, 0); while (waited < 0 && errno == EINTR);
            if (waited < 0 && errno != ECHILD) return std::unexpected(last_error());
            reaped = true;
        }
        master = fd{};
        if (auto r = tree.close(); !r) return r;
        closed = true;
        return {};
    }
};

result<box<session>> start_local(const spawn_options &options) {
    if (!options.initial_size.valid() || options.command.find('\0') != str::npos ||
        options.term.find('\0') != str::npos || options.directory.find('\0') != str::npos)
        return std::unexpected(std::make_error_code(std::errc::invalid_argument));
    auto state = std::make_unique<linux_session>();
    if (auto r = state->tree.create(options.delegated_cgroup); !r) return std::unexpected(r.error());
    state->master = fd(::posix_openpt(O_RDWR | O_NOCTTY | O_CLOEXEC | O_NONBLOCK));
    if (state->master.value < 0 || ::grantpt(state->master.value) < 0 || ::unlockpt(state->master.value) < 0)
        return std::unexpected(last_error());
    char slave_name[PATH_MAX];
    if (int err = ::ptsname_r(state->master.value, slave_name, sizeof(slave_name)))
        return std::unexpected(error_code{err, std::generic_category()});
    str slave(slave_name);
    winsize ws{options.initial_size.rows, options.initial_size.columns, 0, 0};
    int exec_pipe[2];
    if (::pipe2(exec_pipe, O_CLOEXEC) < 0) return std::unexpected(last_error());
    fd exec_read(exec_pipe[0]), exec_write(exec_pipe[1]);
    // Prepare argv and env before clone. The child must avoid allocator locks.
    passwd account{}, *found{};
    std::array<char, 16384> storage;
    int rc = ::getpwuid_r(::geteuid(), &account, storage.data(), storage.size(), &found);
    if (rc || !found) return std::unexpected(error_code{rc ? rc : ENOENT, std::generic_category()});
    str shell = *account.pw_shell ? account.pw_shell : "/bin/sh";
    auto entries = options.environment.value_or(vec<str>{
        "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
        str("HOME=") + account.pw_dir, str("USER=") + account.pw_name,
        str("LOGNAME=") + account.pw_name, "SHELL=" + shell});
    for (const auto &entry : entries)
        if (entry.starts_with("SHELL=") && entry.size() > 6) shell = entry.substr(6);
    const auto name = std::filesystem::path(shell).filename().string();
    vec<str> args{shell};
    if (!options.command.empty()) {
        args.insert(args.end(), {"-c", options.command});
    } else {
        if (options.no_profile) {
            if (name == "bash") args.insert(args.end(), {"--noprofile", "--norc"});
            else if (name == "zsh") args.push_back("-f");
            else if (name == "fish") args.push_back("--no-config");
            else if (name != "sh") return std::unexpected(std::make_error_code(std::errc::not_supported));
        } else if (!options.no_login) {
            if (name != "sh" && name != "bash" && name != "zsh" && name != "fish" &&
                name != "dash" && name != "ash" && name != "ksh")
                return std::unexpected(std::make_error_code(std::errc::not_supported));
            args.push_back("-l");
        }
        args.push_back("-i");
    }
    vec<char *> argv;
    for (auto &arg : args) argv.push_back(arg.data());
    argv.push_back(nullptr);
    vec<char *> env;
    str term = "TERM=" + options.term;
    env.push_back(term.data());
    for (auto &entry : entries) {
        if (entry.find('=') == str::npos || entry.find('\0') != str::npos)
            return std::unexpected(std::make_error_code(std::errc::invalid_argument));
        if (options.no_profile && name == "sh" && entry.starts_with("ENV=")) continue;
        if (!entry.starts_with("TERM=")) env.push_back(entry.data());
    }
    env.push_back(nullptr);
    auto child = state->tree.clone_child();
    if (!child) return std::unexpected(child.error());
    if (*child == 0) {
        state->master = fd{};
        exec_read = fd{};
        auto fail = [&](int code) {
            const int error = errno;
            while (::write(exec_write.value, &error, sizeof(error)) < 0 && errno == EINTR) {}
            ::_exit(code);
        };
        if (::setsid() < 0) fail(126);
        const int slavefd = ::open(slave.c_str(), O_RDWR | O_NOCTTY);
        termios terminal{};
        if (slavefd < 0 || ::ioctl(slavefd, TIOCSCTTY, 0) < 0 ||
            ::ioctl(slavefd, TIOCSWINSZ, &ws) < 0 || ::tcgetattr(slavefd, &terminal) < 0)
            fail(126);
        terminal.c_iflag |= ICRNL | IXON;
        terminal.c_oflag |= OPOST | ONLCR;
        if (::tcsetattr(slavefd, TCSANOW, &terminal) < 0) fail(126);
        for (int i = 0; i != 3; ++i)
            if (::dup2(slavefd, i) < 0) fail(126);
        if (slavefd > 2) ::close(slavefd);
        if (!options.directory.empty() && ::chdir(options.directory.c_str()) < 0) fail(126);
        ::execve(shell.c_str(), argv.data(), env.data());
        fail(127);
    }
    exec_write = fd{};
    int child_error{};
    ssize_t error_size;
    do error_size = ::read(exec_read.value, &child_error, sizeof(child_error));
    while (error_size < 0 && errno == EINTR);
    state->child = *child;
    if (error_size < 0) return std::unexpected(last_error());
    if (error_size > 0) return std::unexpected(error_code{child_error, std::generic_category()});
    return box<session>(std::move(state));
}
} // namespace pty
