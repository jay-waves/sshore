#include "wire.hpp"
#include "session.hpp"
#include "ssh_client.hpp"
#include <boost/corosio/delay.hpp>
#include <libssh/libssh.h>
#include <spdlog/sinks/stdout_color_sinks.h>
#include <spdlog/spdlog.h>
#include <algorithm>
#include <array>
#include <chrono>

#ifdef _WIN32
#include <windows.h>
#include <fcntl.h>
#include <io.h>
#else
#include <cerrno>
#include <csignal>
#include <poll.h>
#include <unistd.h>
#endif
#include <iostream>

using namespace ssho;

namespace {
error_code write_stdout(std::string_view data) {
#ifdef _WIN32
    while (!data.empty()) {
        DWORD n{};
        if (!WriteFile(GetStdHandle(STD_OUTPUT_HANDLE), data.data(),
                       static_cast<DWORD>(std::min<size_t>(data.size(), MAXDWORD)), &n, nullptr))
            return {static_cast<int>(GetLastError()), std::system_category()};
        if (!n) return std::make_error_code(std::errc::io_error);
        data.remove_prefix(n);
    }
#else
    while (!data.empty()) {
        auto n = ::write(STDOUT_FILENO, data.data(), data.size());
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) return {errno ? errno : EIO, std::generic_category()};
        data.remove_prefix(static_cast<size_t>(n));
    }
#endif
    return {};
}

error_code read_stdin(char *data, size_t cap, size_t &count, bool &eof) {
#ifdef _WIN32
    DWORD available{};
    if (!PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE), nullptr, 0, nullptr, &available, nullptr)) {
        auto e = GetLastError();
        if (e == ERROR_BROKEN_PIPE) { eof = true; count = 0; return {}; }
        return {static_cast<int>(e), std::system_category()};
    }
    if (!available) { count = 0; eof = false; return {}; }
    DWORD n{};
    if (!ReadFile(GetStdHandle(STD_INPUT_HANDLE), data, static_cast<DWORD>(std::min<size_t>(cap, MAXDWORD)), &n, nullptr)) {
        auto e = GetLastError();
        if (e == ERROR_BROKEN_PIPE) { eof = true; count = 0; return {}; }
        return {static_cast<int>(e), std::system_category()};
    }
    count = n; eof = n == 0;
#else
    pollfd pfd{STDIN_FILENO, POLLIN | POLLHUP, 0};
    int ready;
    do ready = ::poll(&pfd, 1, 0); while (ready < 0 && errno == EINTR);
    if (ready < 0) return {errno, std::generic_category()};
    if (!ready) { count = 0; eof = false; return {}; }
    auto n = ::read(STDIN_FILENO, data, cap);
    if (n < 0 && errno == EINTR) { count = 0; eof = false; return {}; }
    if (n < 0) return {errno, std::generic_category()};
    count = static_cast<size_t>(n); eof = n == 0;
#endif
    return {};
}

unsigned number(const char *p) { return (unsigned(uint8_t(p[0])) << 8) | uint8_t(p[1]); }

struct remote_session final : pty::session {
    channel_ptr channel;
    bool eof{};
    remote_session(ssh_session ssh, const str &command) : channel(ssh_channel_new(ssh), ssh_channel_free) {
        auto ch = channel.get();
        if (!ch || ssh_channel_open_session(ch) != SSH_OK ||
            ssh_channel_request_pty_size(ch, "xterm-256color", 80, 24) != SSH_OK)
            throw std::runtime_error(ssh_get_error(ssh));
        const int rc = command.empty() ? ssh_channel_request_shell(ch)
                                       : ssh_channel_request_exec(ch, command.c_str());
        if (rc != SSH_OK) throw std::runtime_error(ssh_get_error(ssh));
    }
    result<pty::read_result> read(std::span<std::byte> buffer) override {
        int total = 0;
        for (int stream : {0, 1}) {
            if (static_cast<size_t>(total) == buffer.size()) break;
            int n = ssh_channel_read_nonblocking(channel.get(),
                buffer.data() + total,
                static_cast<uint32_t>(buffer.size() - total), stream);
            if (n == SSH_ERROR) return std::unexpected(std::make_error_code(std::errc::io_error));
            total += (std::max)(n, 0);
        }
        eof = total == 0 && ssh_channel_is_eof(channel.get());
        return pty::read_result{static_cast<size_t>(total), eof};
    }
    result<usize> write(bytes_view data) override {
        const auto count = (std::min<usize>)(data.size(), ssh_channel_window_size(channel.get()));
        if (!count) return 0;
        int n = ssh_channel_write(channel.get(), data.data(), static_cast<uint32_t>(count));
        if (n < 0) return std::unexpected(std::make_error_code(std::errc::io_error));
        return static_cast<size_t>(n);
    }
    result<void> close_write() override {
        if (ssh_channel_send_eof(channel.get()) != SSH_OK)
            return std::unexpected(std::make_error_code(std::errc::io_error));
        return {};
    }
    result<void> resize(pty::size s) override {
        if (!s.valid()) return std::unexpected(std::make_error_code(std::errc::invalid_argument));
        if (ssh_channel_change_pty_size(channel.get(), s.columns, s.rows) != SSH_OK)
            return std::unexpected(std::make_error_code(std::errc::io_error));
        return {};
    }
    result<void> signal(str_view name) override {
        if (ssh_channel_request_send_signal(channel.get(), str(name).c_str()) != SSH_OK)
            return std::unexpected(std::make_error_code(std::errc::io_error));
        return {};
    }
    result<pty::wait_result> wait() override {
        if (!eof) return pty::wait_result{};
        // EOF only ends data. Let libssh receive a later exit request or peer close.
        auto ssh = ssh_channel_get_session(channel.get());
        uint32_t status{};
        char *signal{};
        const int blocking = ssh_is_blocking(ssh);
        ssh_set_blocking(ssh, 0);
        const int rc = ssh_channel_get_exit_state(channel.get(), &status, &signal, nullptr);
        ssh_set_blocking(ssh, blocking);
        if (rc == SSH_ERROR) return std::unexpected(std::make_error_code(std::errc::io_error));
        if (rc == SSH_AGAIN) return pty::wait_result{ssh_channel_is_closed(channel.get()) != 0, {}};
        if (signal) {
            box<char, decltype(&ssh_string_free_char)> owned(signal, ssh_string_free_char);
            return pty::wait_result{true, {}, owned.get()};
        }
        return pty::wait_result{true, static_cast<int>(status)};
    }
    result<void> close() override { if (channel) ssh_channel_close(channel.get()); return {}; }
};

struct framed_input {
    str pending;
    size_t sent{};
    bool eof{};

    // Read no further than the current frame. A short PTY write must not
    // reorder following control requests or prevent output from draining.
    enum class state { idle, progress, closed, cancel };

    state step(pty::session &session) {
        if (eof) {
            auto closed = session.close_write();
            if (!closed && closed.error() == std::errc::resource_unavailable_try_again) return state::idle;
            if (!closed) throw std::system_error(closed.error());
            return state::closed;
        }
        std::array<char, 8192> input;
        while (pending.size() < 3 || pending.size() < 3 + number(pending.data() + 1)) {
            const size_t target = pending.size() < 3 ? 3 : 3 + number(pending.data() + 1);
            size_t count{};
            if (auto e = read_stdin(input.data(), (std::min)(input.size(), target - pending.size()), count, eof))
                throw std::system_error(e);
            if (eof && !pending.empty()) throw std::runtime_error("incomplete input frame");
            if (!count) return eof ? state::progress : state::idle;
            pending.append(input.data(), count);
        }
        const str_view payload(pending.data() + 3, pending.size() - 3);
        if (pending.front() == 'X' && payload.empty()) return state::cancel;
        if (pending.front() == 'E' && payload.empty()) {
            auto closed = session.close_write();
            if (!closed && closed.error() == std::errc::resource_unavailable_try_again) return state::idle;
            if (!closed) throw std::system_error(closed.error());
        } else if (pending.front() == 'D') {
            if (sent < payload.size()) {
                auto bytes = std::as_bytes(std::span(payload.data(), payload.size()));
                auto n = session.write(bytes.subspan(sent));
                if (!n) throw std::system_error(n.error());
                sent += *n;
                if (sent < payload.size()) return *n ? state::progress : state::idle;
            }
        } else if (pending.front() == 'R' && payload.size() == 4) {
            const auto x = number(payload.data()), y = number(payload.data() + 2);
            if (!pty::size::valid(x, y)) throw std::runtime_error("invalid size");
            auto resized = session.resize({static_cast<u16>(x), static_cast<u16>(y)});
            if (!resized) throw std::system_error(resized.error());
        } else if (pending.front() == 'S' && !payload.empty() && payload.size() <= 64 &&
                   payload.find_first_not_of("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") == str_view::npos) {
            auto signaled = session.signal(payload);
            if (!signaled) throw std::system_error(signaled.error());
        } else {
            throw std::runtime_error("invalid frame");
        }
        pending.clear();
        sent = 0;
        return state::progress;
    }
};

task<void> pump(pty::session &session, int &status) {
    framed_input framed;
    std::array<std::byte, 32768> output{};
    bool input_eof{};
    pty::wait_result exit;
    for (;;) {
        auto read = session.read(output);
        if (!read) throw std::system_error(read.error());
        if (read->bytes) {
            if (auto e = write_stdout({reinterpret_cast<const char *>(output.data()), read->bytes}); e)
                throw std::system_error(e);
        }
        if (!exit.exited) {
            auto child = session.wait();
            if (!child) throw std::system_error(child.error());
            exit = *child;
        }
        if (exit.exited && read->eof) {
            if (!exit.signal.empty()) std::cerr << "exit signal " << exit.signal << '\n';
            else if (!exit.status) std::cerr << "missing exit status\n";
            status = exit.status.value_or(255);
            co_return;
        }
        if (!exit.exited && !input_eof) {
            const auto input = framed.step(session);
            if (input == framed_input::state::cancel) co_return;
            if (input == framed_input::state::progress) continue;
            input_eof = input == framed_input::state::closed;
        }
        if (read->bytes) continue;
        auto [error] = co_await csio::delay(std::chrono::milliseconds(5));
        if (error) throw std::system_error(error);
    }
}

int serve(csio::io_context &context, pty::session &session) {
#ifndef _WIN32
    // Install after local spawn. A lost output pipe must unwind tree ownership.
    std::signal(SIGPIPE, SIG_IGN);
#endif
    int status = 0;
    auto operation = [&]() -> task<results<>> {
        try { co_await pump(session, status); }
        catch (const std::exception &e) { std::cerr << e.what() << '\n'; status = 1; }
        co_return {error_code{}};
    };
    return ssho::run(context, operation()) ? 1 : status;
}
}

int main(int argc, char **argv) try {
    cxxopts::Options options("ssho-pty", "SSH terminal client");
    options.add_options()
        ("local", "Local worker command", cxxopts::value<str>())
        ("shell", "Interactive local shell")
        ("exec", "SSH command instead of a shell", cxxopts::value<str>())
        ("peer-key", "Worker host public key", cxxopts::value<str>())
        ("client-key", "Worker client private key", cxxopts::value<str>())
#ifdef _WIN32
        ("wsl", "WSL distribution", cxxopts::value<str>())
        ("worker", "Trusted WSL worker command", cxxopts::value<str>()->default_value("ssho-shell"))
#else
        ("no-login", "Skip local login shell startup")
        ("no-profile", "Skip local interactive startup files")
#endif
        ("help", "Show help");
    add_ssh_options(options);
    auto args = options.parse(argc, argv);
    if (args.count("help")) { std::cout << options.help(); return 0; }
    if (!args.unmatched().empty()) throw std::invalid_argument("unexpected argument");
    spdlog::set_default_logger(spdlog::stderr_color_mt("pty"));
    const bool local = args.count("local") || args.count("shell");
    pty::worker_route route;
#ifdef _WIN32
    _setmode(_fileno(stdin), _O_BINARY);
    _setmode(_fileno(stdout), _O_BINARY);
    if (args.count("wsl")) {
        route.distro = args["wsl"].as<str>();
        route.command = args["worker"].as<str>();
        if (route.distro.empty() || local || !args.count("peer-key"))
            throw std::invalid_argument("use --wsl DISTRO with --peer-key FILE");
    } else if (args.count("worker")) throw std::invalid_argument("--worker requires --wsl");
#else
    route.no_login = args.count("no-login");
    route.no_profile = args.count("no-profile");
    if ((route.no_login || route.no_profile) && !args.count("shell"))
        throw std::invalid_argument("startup flags require --shell");
#endif
    const bool managed = local || !route.distro.empty();
    if ((managed && args.count("ssh-host")) || (local && args.count("exec")) ||
        (args.count("shell") && args.count("local")) ||
        (!managed && (args.count("client-key") || args.count("peer-key"))))
        throw std::invalid_argument("conflicting terminal routes");
    str command = args.count("exec") ? args["exec"].as<str>() : str{};
    if (args.count("local")) command = args["local"].as<str>();
    initialize_network();
    auto run_channel = [&](auto &context, ssh_session ssh) {
        remote_session remote(ssh, command);
        return serve(context, remote);
    };
    if (managed) {
        auto peer = args.count("peer-key") ? args["peer-key"].as<str>() : pty::key_path("ssho_host.pub");
        auto identity = args.count("client-key") ? args["client-key"].as<str>() : pty::key_path("ssho_client");
        csio::io_context context;
        return pty::over_worker(route, [&](socket_t fd) {
            return pty::connect_worker(fd, identity, peer, [&](ssh_session ssh) {
                return run_channel(context, ssh);
            });
        });
    }
    ssh_options client;
    parse_ssh(client, args);
    client.reconnect = false;
    return with_ssh(client, [&](auto &context, auto &, ssh_session ssh, bool &) {
        return run_channel(context, ssh);
    });
} catch (const std::exception &e) { std::cerr << e.what() << '\n'; return 1; }
