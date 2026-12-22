#include "wire.hpp"
#include "session.hpp"
#include "command.hpp"
#include "ssh_client.hpp"
#include <boost/corosio/delay.hpp>
#include <libssh/libssh.h>
#include <spdlog/sinks/stdout_color_sinks.h>
#include <spdlog/spdlog.h>
#include <algorithm>
#include <array>
#include <chrono>
#include <cstdlib>
#include <cstdio>

#ifdef _WIN32
#include "windows/wsl.hpp"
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

#ifdef _WIN32
int account_stream(ssh_session ssh, int port) {
    channel_ptr channel(nullptr, ssh_channel_free);
    if (port) {
        channel.reset(ssh_channel_new(ssh));
        if (!channel || ssh_channel_open_forward(channel.get(), "127.0.0.1", port, "127.0.0.1", 0) != SSH_OK)
            throw std::runtime_error(ssh_get_error(ssh));
    } else {
        channel = execute(ssh, "ssho service");
    }
    auto ch = channel.get();
    std::array<char, 32768> input{}, output{};
    str_view pending;
    bool eof = false;
    for (;;) {
        bool progress = false;
        for (int stream = 0; stream < 2; ++stream) {
            int n = ssh_channel_read_nonblocking(ch, output.data(), output.size(), stream);
            if (n == SSH_ERROR) throw std::runtime_error(ssh_get_error(ssh));
            if (n <= 0) continue;
            if (stream) std::cerr.write(output.data(), n);
            else if (auto e = write_stdout({output.data(), static_cast<size_t>(n)})) throw std::system_error(e);
            progress = true;
        }
        if (!progress && ssh_channel_is_eof(ch)) return 0;
        if (!eof && pending.empty()) {
            size_t n{};
            if (auto e = read_stdin(input.data(), input.size(), n, eof)) throw std::system_error(e);
            pending = {input.data(), n};
            if (eof && ssh_channel_send_eof(ch) != SSH_OK) throw std::runtime_error(ssh_get_error(ssh));
        }
        if (!pending.empty() && ssh_channel_window_size(ch)) {
            auto count = (std::min<size_t>)(pending.size(), ssh_channel_window_size(ch));
            int n = ssh_channel_write(ch, pending.data(), static_cast<uint32_t>(count));
            if (n < 0) throw std::runtime_error(ssh_get_error(ssh));
            pending.remove_prefix(n);
            progress |= n > 0;
        }
        if (!progress) Sleep(1);
    }
}
#endif

unsigned number(const char *p) { return (unsigned(uint8_t(p[0])) << 8) | uint8_t(p[1]); }

void output_frame(char tag, str_view payload = {}) {
    if (payload.size() > 65535) throw std::length_error("PTY output frame too large");
    const char header[]{tag, static_cast<char>(payload.size() >> 8), static_cast<char>(payload.size())};
    if (auto e = write_stdout({header, sizeof header})) throw std::system_error(e);
    if (auto e = write_stdout(payload)) throw std::system_error(e);
}

struct remote_session final : pty::session {
    channel_ptr channel;
    bool eof{}, metadata{}, identified{};
    str report;
    remote_session(ssh_session ssh, const pty::spawn_options &options, bool info)
        : channel(ssh_channel_new(ssh), ssh_channel_free), metadata(info) {
        auto ch = channel.get();
        const auto &command = options.command;
        auto send = [&](const char *key, const str &value) {
            return value.empty() || ssh_channel_request_env(ch, key, value.c_str()) == SSH_OK;
        };
        // ECHO, input speed and output speed in RFC 4254 wire order.
        constexpr unsigned char modes[]{53,0,0,0,1, 128,0,0,56,64, 129,0,0,56,64, 0};
        if (!ch || ssh_channel_open_session(ch) != SSH_OK ||
            (metadata && !send("SSHO_INFO", "1")) ||
            !send("SSHO_ID", options.task_id) || !send("SSHO_HOME", options.home) ||
            !send("SSHO_DIRECTORY", options.directory) || !send("SSHO_EXECUTABLE", options.hosted_executable) ||
            (options.no_profile && !send("SSHO_NO_PROFILE", "1")) ||
            ssh_channel_request_pty_size_modes(ch, options.term.c_str(), options.initial_size.columns,
                                               options.initial_size.rows, modes, sizeof(modes)) != SSH_OK)
            throw std::runtime_error(ssh_get_error(ssh));
        for (const auto &arg : options.arguments)
            if (ssh_channel_request_env(ch, "SSHO_ARG", arg.c_str()) != SSH_OK)
                throw std::runtime_error(ssh_get_error(ssh));
        const int rc = command.empty() ? ssh_channel_request_shell(ch)
                                       : ssh_channel_request_exec(ch, command.c_str());
        if (rc != SSH_OK) throw std::runtime_error(ssh_get_error(ssh));
    }
    result<pty::read_result> read(std::span<std::byte> buffer) override {
        if (metadata) {
            int n = ssh_channel_read_nonblocking(channel.get(), buffer.data(),
                                                static_cast<u32>(buffer.size()), 1);
            if (n == SSH_ERROR) return std::unexpected(std::make_error_code(std::errc::io_error));
            if (n > 0) {
                report.append(reinterpret_cast<const char *>(buffer.data()), static_cast<usize>(n));
                while (report.size() >= 2) {
                    const auto length = number(report.data());
                    if (report.size() < 2 + length) break;
                    output_frame('I', str_view(report).substr(2, length));
                    identified = true;
                    report.erase(0, 2 + length);
                }
                // Drain metadata before reporting EOF, including for short commands.
                return pty::read_result{};
            }
            if (!identified || !report.empty()) {
                if (ssh_channel_is_eof(channel.get()))
                    return std::unexpected(std::make_error_code(std::errc::protocol_error));
                return pty::read_result{};
            }
        }
        int total = 0;
        for (int stream = 0; stream < (metadata ? 1 : 2); ++stream) {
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
        } else if (pending.front() == 'I' && payload.empty()) {
            auto requested = session.signal("INFO@sshore");
            if (!requested) throw std::system_error(requested.error());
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

task<void> pump(pty::session &session, int &status, bool framed_output) {
    if (framed_output) output_frame('R');
    framed_input framed;
    std::array<std::byte, 32768> output{};
    bool input_eof{};
    pty::wait_result exit;
    for (;;) {
        auto read = session.read(output);
        if (!read) throw std::system_error(read.error());
        if (read->bytes) {
            const str_view bytes{reinterpret_cast<const char *>(output.data()), read->bytes};
            if (framed_output) output_frame('D', bytes);
            else if (auto e = write_stdout(bytes)) throw std::system_error(e);
        }
        if (!exit.exited) {
            auto child = session.wait();
            if (!child) throw std::system_error(child.error());
            exit = *child;
        }
        if (exit.exited && read->eof) {
            if (framed_output) {
                if (!exit.signal.empty()) output_frame('S', exit.signal);
                else if (exit.status) output_frame('C', std::to_string(static_cast<u32>(*exit.status)));
                else output_frame('M');
                co_return;
            }
            if (!exit.signal.empty()) std::cerr << "exit signal " << exit.signal << '\n';
            else if (!exit.status) std::cerr << "missing exit status\n";
            status = exit.status.value_or(255);
            co_return;
        }
        if (!exit.exited && !input_eof) {
            const auto input = framed.step(session);
            if (input == framed_input::state::cancel) {
                if (framed_output) output_frame('X');
                co_return;
            }
            if (input == framed_input::state::progress) continue;
            input_eof = input == framed_input::state::closed;
        }
        if (read->bytes) continue;
        auto [error] = co_await csio::delay(std::chrono::milliseconds(5));
        if (error) throw std::system_error(error);
    }
}

int serve(csio::io_context &context, pty::session &session, bool framed_output) {
#ifndef _WIN32
    // Install after local spawn. A lost output pipe must unwind tree ownership.
    std::signal(SIGPIPE, SIG_IGN);
#endif
    int status = 0;
    auto operation = [&]() -> task<results<>> {
        try { co_await pump(session, status, framed_output); }
        catch (const std::exception &e) { std::cerr << e.what() << '\n'; status = 1; }
        co_return {error_code{}};
    };
    return ssho::run(context, operation()) ? 1 : status;
}
}

int main(int argc, char **argv) try {
    cxxopts::Options options("ssho-pty", "SSH terminal client");
    options.custom_help("[options] [-- COMMAND [ARG...]]");
    options.add_options()
        ("framed-output", "Report channel readiness, bytes and exit state in frames")
        ("local", "Local worker command", cxxopts::value<str>())
        ("shell", "Interactive local shell")
        ("cols", "Initial columns", cxxopts::value<unsigned>()->default_value("80"))
        ("rows", "Initial rows", cxxopts::value<unsigned>()->default_value("24"))
        ("term", "Requested terminal type", cxxopts::value<str>())
        ("task-id", "Managed shell TaskID", cxxopts::value<str>())
        ("home", "Managed account home", cxxopts::value<str>())
        ("directory", "Initial working directory", cxxopts::value<str>())
        ("hosted-executable", "Hosted ssho executable", cxxopts::value<str>())
        ("exec", "SSH command instead of a shell", cxxopts::value<str>())
        ("peer-key", "Worker host public key", cxxopts::value<str>())
        ("client-key", "Worker client private key", cxxopts::value<str>())
#ifdef _WIN32
        ("no-profile", "Skip shell startup files")
        ("account", "Run the WSL account service over SSH")
        ("account-port", "Forward to a guest daemon loopback port", cxxopts::value<int>())
        ("service", "Connect the SSH client to the WSL account service")
        ("wsl", "WSL distribution", cxxopts::value<str>())
        ("plain-wsl", "Open a WSL console directly", cxxopts::value<str>())
        ("worker", "Trusted WSL worker command", cxxopts::value<str>()->default_value(
            "/usr/lib/ssho/ssho-shell"))
#else
        ("no-login", "Skip local login shell startup")
        ("no-profile", "Skip local interactive startup files")
#endif
        ("help", "Show help");
    add_ssh_options(options);
    auto end = argv + argc;
    auto separator = std::find(argv + 1, end, str_view("--"));
    auto args = options.parse(static_cast<int>(separator - argv), argv);
    if (args.count("help")) { std::cout << options.help(); return 0; }
    if (!args.unmatched().empty()) throw std::invalid_argument("unexpected argument");
    spdlog::set_default_logger(spdlog::stderr_color_mt("pty"));
    const bool local = args.count("local") || args.count("shell");
    pty::worker_route route;
#ifdef _WIN32
    _setmode(_fileno(stdin), _O_BINARY);
    _setmode(_fileno(stdout), _O_BINARY);
    if (args.count("account") || args.count("account-port")) {
        if (!args.count("wsl") || separator != end || args.arguments().size() != 2)
            throw std::invalid_argument("use --wsl DISTRO with --account or --account-port PORT");
        int port = args.count("account-port") ? args["account-port"].as<int>() : 0;
        route.distro = args["wsl"].as<str>();
        if (route.distro.empty() || port < 0 || port > 65535 || (!port && args.count("account-port")))
            throw std::invalid_argument("invalid WSL account endpoint");
        route.command = args["worker"].as<str>() + " --service";
        initialize_network();
        return pty::over_worker(route, [&](socket_t fd) {
            return pty::connect_worker(fd, pty::worker_auth::vsock_service, {}, {},
                [&](ssh_session ssh) { return account_stream(ssh, port); });
        });
    }
    if (args.count("service")) {
        if (!args.count("wsl") || separator != end ||
            args.arguments().size() != 2 + args.count("worker"))
            throw std::invalid_argument("use --service --wsl DISTRO [--worker COMMAND]");
        route.distro = args["wsl"].as<str>();
        if (route.distro.empty()) throw std::invalid_argument("empty WSL distribution");
        route.command = args["worker"].as<str>() + " --service";
        initialize_network();
        return pty::over_worker(route, pty::relay_stdio);
    }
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
    pty::spawn_options launch;
    if (separator != end) {
        if (args.count("exec") || args.count("local") || separator + 1 == end || !separator[1][0])
            throw std::invalid_argument("expected -- COMMAND [ARG...] without --exec or --local");
        if (managed) {
            launch.command = separator[1];
            launch.arguments.assign(separator + 2, end);
        } else {
            str words;
            for (auto it = separator + 1; it != end; ++it) pty::append_word(words, *it);
            launch.command = "sh -lc";
            pty::append_word(launch.command, words);
        }
    }
    if (args.count("exec")) launch.command = args["exec"].as<str>();
#ifdef _WIN32
    if (args.count("plain-wsl")) {
        if (args.arguments().size() != 1)
            throw std::invalid_argument("use --plain-wsl DISTRO [-- COMMAND [ARG...]]");
        auto code = wsl::launch_interactive(args["plain-wsl"].as<str>(), launch.command);
        if (!code) throw std::system_error(code.error(), "launch WSL console");
        return static_cast<int>(*code);
    }
#endif
    if (args.count("local")) launch.command = args["local"].as<str>();
    const auto cols = args["cols"].as<unsigned>(), rows = args["rows"].as<unsigned>();
    if (!pty::size::valid(cols, rows)) throw std::invalid_argument("invalid PTY dimensions");
    launch.initial_size = {static_cast<u16>(cols), static_cast<u16>(rows)};
    if (auto term = std::getenv("TERM"); term && *term && str_view(term) != "dumb") launch.term = term;
    if (args.count("term")) launch.term = args["term"].as<str>();
    auto managed_option = [&](const char *name, str &value) {
        if (!args.count(name)) return;
        if (!managed) throw std::invalid_argument("worker options need a managed endpoint");
        value = args[name].as<str>();
    };
    managed_option("task-id", launch.task_id);
    managed_option("home", launch.home);
    managed_option("directory", launch.directory);
    managed_option("hosted-executable", launch.hosted_executable);
#ifdef _WIN32
    if (args.count("no-profile") && !managed) throw std::invalid_argument("--no-profile requires a worker");
    launch.no_profile = args.count("no-profile");
#endif
    initialize_network();
    auto run_channel = [&](auto &context, ssh_session ssh) {
        remote_session remote(ssh, launch, managed && args.count("framed-output"));
        return serve(context, remote, args.count("framed-output") != 0);
    };
    if (managed) {
        auto peer = args.count("peer-key") ? args["peer-key"].as<str>() : pty::key_path("ssho_host.pub");
        auto identity = args.count("client-key") ? args["client-key"].as<str>() : pty::key_path("ssho_client");
        csio::io_context context;
        return pty::over_worker(route, [&](socket_t fd) {
            return pty::connect_worker(fd, pty::worker_auth::pinned, identity, peer, [&](ssh_session ssh) {
                return run_channel(context, ssh);
            });
        });
    }
    // Authentication consumes one line with std::cin. Do not buffer the
    // following binary frames, which the pump reads from the native handle.
    std::setvbuf(stdin, nullptr, _IONBF, 0);
    ssh_options client;
    parse_ssh(client, args);
    client.reconnect = false;
    return with_ssh(client, [&](auto &context, auto &, ssh_session ssh, bool &) {
        return run_channel(context, ssh);
    });
} catch (const std::exception &e) { std::cerr << e.what() << '\n'; return 1; }
