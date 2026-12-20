#include "unique_fd.hpp"
#include "try.hpp"
#include "session.hpp"
#include "process_tree.hpp"
#include "process.hpp"

#include <cerrno>
#include <chrono>
#include <ranges>
#include <poll.h>
#include <sys/syscall.h>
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
// RFC 4254 section 8. Skip unknown uint32 modes, stop at extension opcodes.
bool apply_modes(termios &t, std::span<const unsigned char> modes) {
    while (!modes.empty()) {
        auto op = modes.front();
        if (!op || op >= 160) return true;
        if (modes.size() < 5) return false;
        u32 value = (u32(modes[1]) << 24) | (u32(modes[2]) << 16) | (u32(modes[3]) << 8) | modes[4];
        modes = modes.subspan(5);
        auto flag = [value](tcflag_t &bits, tcflag_t mask) {
            if (value) bits |= mask;
            else bits &= ~mask;
        };
        switch (op) {
        case 1: if (value <= 255) t.c_cc[VINTR] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 2: if (value <= 255) t.c_cc[VQUIT] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 3: if (value <= 255) t.c_cc[VERASE] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 4: if (value <= 255) t.c_cc[VKILL] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 5: if (value <= 255) t.c_cc[VEOF] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 6: if (value <= 255) t.c_cc[VEOL] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 7: if (value <= 255) t.c_cc[VEOL2] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 8: if (value <= 255) t.c_cc[VSTART] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 9: if (value <= 255) t.c_cc[VSTOP] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 10: if (value <= 255) t.c_cc[VSUSP] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 12: if (value <= 255) t.c_cc[VREPRINT] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 13: if (value <= 255) t.c_cc[VWERASE] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 14: if (value <= 255) t.c_cc[VLNEXT] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 18: if (value <= 255) t.c_cc[VDISCARD] = value == 255 ? _POSIX_VDISABLE : value; break;
        case 30: flag(t.c_iflag, IGNPAR); break;
        case 31: flag(t.c_iflag, PARMRK); break;
        case 32: flag(t.c_iflag, INPCK); break;
        case 33: flag(t.c_iflag, ISTRIP); break;
        case 34: flag(t.c_iflag, INLCR); break;
        case 35: flag(t.c_iflag, IGNCR); break;
        case 36: flag(t.c_iflag, ICRNL); break;
        case 37: flag(t.c_iflag, IUCLC); break;
        case 38: flag(t.c_iflag, IXON); break;
        case 39: flag(t.c_iflag, IXANY); break;
        case 40: flag(t.c_iflag, IXOFF); break;
        case 41: flag(t.c_iflag, IMAXBEL); break;
        case 42: flag(t.c_iflag, IUTF8); break;
        case 50: flag(t.c_lflag, ISIG); break;
        case 51: flag(t.c_lflag, ICANON); break;
        case 52: flag(t.c_lflag, XCASE); break;
        case 53: flag(t.c_lflag, ECHO); break;
        case 54: flag(t.c_lflag, ECHOE); break;
        case 55: flag(t.c_lflag, ECHOK); break;
        case 56: flag(t.c_lflag, ECHONL); break;
        case 57: flag(t.c_lflag, NOFLSH); break;
        case 58: flag(t.c_lflag, TOSTOP); break;
        case 59: flag(t.c_lflag, IEXTEN); break;
        case 60: flag(t.c_lflag, ECHOCTL); break;
        case 61: flag(t.c_lflag, ECHOKE); break;
        case 62: flag(t.c_lflag, PENDIN); break;
        case 70: flag(t.c_oflag, OPOST); break;
        case 71: flag(t.c_oflag, OLCUC); break;
        case 72: flag(t.c_oflag, ONLCR); break;
        case 73: flag(t.c_oflag, OCRNL); break;
        case 74: flag(t.c_oflag, ONOCR); break;
        case 75: flag(t.c_oflag, ONLRET); break;
        case 90: if (value) t.c_cflag = (t.c_cflag & ~CSIZE) | CS7; break;
        case 91: if (value) t.c_cflag = (t.c_cflag & ~CSIZE) | CS8; break;
        case 92: flag(t.c_cflag, PARENB); break;
        case 93: flag(t.c_cflag, PARODD); break;
        case 128:
        case 129:
            for (auto [baud, speed] : {std::pair{9600u, B9600}, {19200u, B19200}, {38400u, B38400},
                                       {57600u, B57600}, {115200u, B115200}, {230400u, B230400}}) {
                if (baud != value) continue;
                if (op == 128) ::cfsetispeed(&t, speed);
                else ::cfsetospeed(&t, speed);
                break;
            }
            break;
        }
    }
    return true;
}

result<str> shell_path(str shell, const vec<str> &env, const str &directory) {
    namespace fs = std::filesystem;
    fs::path program(shell);
    if (program.is_absolute()) return shell;
    if (program.has_parent_path()) return program.string();
    str_view path;
    for (const auto &item : env)
        if (item.starts_with("PATH=")) path = str_view(item).substr(5);
    for (auto part : path | std::views::split(':')) {
        fs::path dir(str(part.begin(), part.end()));
        auto candidate = fs::path(directory) / dir / program;
        error_code ec;
        if (!fs::is_regular_file(candidate, ec) || ::access(candidate.c_str(), X_OK)) continue;
        if (!dir.is_absolute()) return std::unexpected(std::make_error_code(std::errc::permission_denied));
        return candidate.string();
    }
    return std::unexpected(std::make_error_code(std::errc::no_such_file_or_directory));
}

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
    using clock = std::chrono::steady_clock;
    opt<clock::time_point> restore_at;
    winsize original{}, temporary{};

    // A real width change prompts applications that ignore an unchanged SIGWINCH.
    // Restore on the event loop so other panes keep draining during the 30 ms delay.
    bool redraw() {
        if (restore_at) return true;
        if (::ioctl(master.value, TIOCGWINSZ, &original) || original.ws_col <= 1) return false;
        temporary = original;
        --temporary.ws_col;
        if (::ioctl(master.value, TIOCSWINSZ, &temporary)) return false;
        restore_at = clock::now() + std::chrono::milliseconds(30);
        return true;
    }
    void restore_width() {
        if (!restore_at || clock::now() < *restore_at) return;
        restore_at.reset();
        winsize current{};
        if (!::ioctl(master.value, TIOCGWINSZ, &current) &&
            std::memcmp(&current, &temporary, sizeof(current)) == 0)
            ::ioctl(master.value, TIOCSWINSZ, &original);
    }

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
        restore_at.reset();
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
        if (mapping->number == SIGWINCH && redraw()) return {};
        if (::kill(-group, mapping->number) < 0) return std::unexpected(last_error());
        return {};
    }
    result<wait_result> wait() override {
        std::lock_guard lock(mutex);
        if (reaped) return outcome;
        restore_width();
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
        TRY(tree.kill());
        return outcome;
    }
    result<void> close() override {
        std::lock_guard lock(mutex);
        if (closed) return {};
        // Closing the master hangs up the controlling terminal. Wait only for
        // the leader, then kill any descendants that escaped the foreground group.
        master = fd{};
        if (!reaped && child > 0) {
            fd leader(static_cast<int>(::syscall(SYS_pidfd_open, child, 0)));
            if (leader.value >= 0) {
                pollfd exited{leader.value, POLLIN, 0};
                ::poll(&exited, 1, 2000);
            }
        }
        TRY(tree.kill());
        if (!reaped && child > 0) {
            pid_t waited;
            do waited = ::waitpid(child, nullptr, 0); while (waited < 0 && errno == EINTR);
            if (waited < 0 && errno != ECHILD) return std::unexpected(last_error());
            reaped = true;
        }
        TRY(tree.close());
        closed = true;
        return {};
    }
};

result<box<session>> start_local(const spawn_options &options) {
    if (!options.initial_size.valid() || options.command.find('\0') != str::npos ||
        options.term.find('\0') != str::npos || options.directory.find('\0') != str::npos)
        return std::unexpected(std::make_error_code(std::errc::invalid_argument));
    auto state = std::make_unique<linux_session>();
    TRY(state->tree.create(options.delegated_cgroup));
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
    TRY_VALUE(executable, shell_path(shell, entries, options.directory));
    const auto name = std::filesystem::path(shell).filename().string();
    vec<str> args{shell};
    if (!options.command.empty()) {
        auto command = options.command;
        for (const auto &arg : options.arguments) {
            command += " '";
            for (char c : arg) {
                if (c == '\'') command += "'\\''";
                else command += c;
            }
            command += '\'';
        }
        args.push_back("-c");
        args.push_back(std::move(command));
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
    TRY_VALUE(child, state->tree.clone_child());
    if (child == 0) {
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
        if (!apply_modes(terminal, options.modes)) {
            errno = EINVAL;
            fail(126);
        }
        if (::tcsetattr(slavefd, TCSANOW, &terminal) < 0) fail(126);
        for (int i = 0; i != 3; ++i)
            if (::dup2(slavefd, i) < 0) fail(126);
        if (slavefd > 2) ::close(slavefd);
        if (!options.directory.empty() && ::chdir(options.directory.c_str()) < 0) fail(126);
        ::execve(executable.c_str(), argv.data(), env.data());
        fail(127);
    }
    exec_write = fd{};
    int child_error{};
    ssize_t error_size;
    do error_size = ::read(exec_read.value, &child_error, sizeof(child_error));
    while (error_size < 0 && errno == EINTR);
    state->child = child;
    if (error_size < 0) return std::unexpected(last_error());
    if (error_size > 0) return std::unexpected(error_code{child_error, std::generic_category()});
    return box<session>(std::move(state));
}
} // namespace pty
