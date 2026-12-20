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
    bool status_known{};
    int exit_status{};
    explicit remote_session(ssh_session ssh) : channel(ssh_channel_new(ssh), ssh_channel_free) {
        auto ch = channel.get();
        if (!ch || ssh_channel_open_session(ch) != SSH_OK ||
            ssh_channel_request_pty_size(ch, "xterm-256color", 80, 24) != SSH_OK ||
            ssh_channel_request_shell(ch) != SSH_OK) throw std::runtime_error(ssh_get_error(ssh));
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
        if (total == 0 && ssh_channel_is_eof(channel.get())) {
            eof = true;
            if (!ssh_channel_is_closed(channel.get())) ssh_channel_close(channel.get());
        }
        return pty::read_result{static_cast<size_t>(total), eof};
    }
    result<usize> write(bytes_view data) override {
        int n = ssh_channel_write(channel.get(), data.data(), static_cast<uint32_t>(data.size()));
        if (n < 0) return std::unexpected(std::make_error_code(std::errc::io_error));
        return static_cast<size_t>(n);
    }
    result<void> close_write() override {
        if (ssh_channel_send_eof(channel.get()) != SSH_OK)
            return std::unexpected(std::make_error_code(std::errc::io_error));
        return {};
    }
    result<void> resize(pty::size s) override {
        if (ssh_channel_change_pty_size(channel.get(), s.columns, s.rows) != SSH_OK)
            return std::unexpected(std::make_error_code(std::errc::io_error));
        return {};
    }
    result<void> signal(str_view) override { return std::unexpected(std::make_error_code(std::errc::operation_not_supported)); }
    result<pty::wait_result> wait() override {
        if (!eof) return pty::wait_result{};
        if (!ssh_channel_is_closed(channel.get())) return pty::wait_result{};
        if (!status_known) {
            uint32_t status{};
            status_known = ssh_channel_get_exit_state(channel.get(), &status, nullptr, nullptr) == SSH_OK;
            if (status_known) exit_status = static_cast<int>(status);
        }
        return pty::wait_result{true, status_known ? opt<int>{exit_status} : opt<int>{}};
    }
    result<void> close() override { if (channel) ssh_channel_close(channel.get()); return {}; }
};

struct framed_input {
    static constexpr size_t max_frame = 3 + 65535;
    std::string pending;

    template <class Data, class Resize>
    void consume(std::string_view incoming, Data &&data, Resize &&resize) {
        if (incoming.size() > max_frame || pending.size() > max_frame - incoming.size())
            throw std::runtime_error("input frame exceeds limit");
        pending.append(incoming);
        std::string_view rest(pending);
        while (rest.size() >= 3) {
            unsigned length = number(rest.data() + 1);
            if (rest[0] != 'D' && !(rest[0] == 'R' && length == 4))
                throw std::runtime_error("invalid frame");
            if (rest.size() < 3 + length) break;
            auto payload = rest.substr(3, length);
            if (rest[0] == 'D') data(payload);
            else {
                unsigned x = number(payload.data()), y = number(payload.data() + 2);
                if (!x || !y || x > 32767 || y > 32767) throw std::runtime_error("invalid size");
                resize(pty::size{static_cast<u16>(x), static_cast<u16>(y)});
            }
            rest.remove_prefix(3 + length);
        }
        pending.erase(0, pending.size() - rest.size());
    }
    void finish() const {
        if (!pending.empty()) throw std::runtime_error("incomplete input frame");
    }
};

task<void> pump(pty::session &session, int &status) {
    framed_input framed;
    std::array<std::byte, 32768> output{};
    std::array<char, 8192> input{};
    bool input_eof{};
    for (;;) {
        auto read = session.read(output);
        if (!read) throw std::system_error(read.error());
        if (read->bytes) {
            if (auto e = write_stdout({reinterpret_cast<const char *>(output.data()), read->bytes}); e) throw std::system_error(e);
        }
        auto child_status = session.wait();
        if (!child_status) throw std::system_error(child_status.error());
        if (child_status->exited) { status = child_status->status.value_or(0); co_return; }
        size_t count{};
        if (!input_eof) {
            bool eof{};
            if (auto e = read_stdin(input.data(), input.size(), count, eof); e) throw std::system_error(e);
            if (eof) {
                framed.finish();
                auto closed = session.close_write();
                if (!closed) throw std::system_error(closed.error());
                input_eof = true;
            }
        }
        if (count) framed.consume(std::string_view(input.data(), count), [&](std::string_view payload) {
            auto bytes = bytes_view(reinterpret_cast<const std::byte *>(payload.data()), payload.size());
            size_t sent{};
            while (sent < bytes.size()) {
                auto n = session.write(bytes.subspan(sent));
                if (!n) throw std::system_error(n.error());
                if (!*n) throw std::runtime_error("session write made no progress");
                sent += *n;
            }
        }, [&](pty::size value) {
            auto resized = session.resize(value);
            if (!resized) throw std::system_error(resized.error());
        });
        auto [error] = co_await csio::delay(std::chrono::milliseconds(5));
        if (error) throw std::system_error(error);
    }
}

int serve(csio::io_context &context, pty::session &session) {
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
    cxxopts::Options options("ssho-pty", "PTY worker. Use --local or SSH client options.");
    options.add_options()("local", "UTF-8 shell command", cxxopts::value<std::string>())("help", "Show help");
#ifdef _WIN32
    options.add_options()
        ("wsl", "WSL distribution", cxxopts::value<std::string>())
        ("worker", "Linux worker command on raw stdio", cxxopts::value<std::string>());
#endif
    add_ssh_options(options);
    auto args = options.parse(argc, argv);
    if (args.count("help")) { std::cout << options.help(); return 0; }
    if (!args.unmatched().empty()) throw std::invalid_argument("unexpected argument");
    spdlog::set_default_logger(spdlog::stderr_color_mt("pty"));
#ifdef _WIN32
    _setmode(_fileno(stdin), _O_BINARY); _setmode(_fileno(stdout), _O_BINARY);
    if (args.count("wsl") || args.count("worker")) {
        if (!args.count("wsl") || !args.count("worker") || args.arguments().size() != 2)
            throw std::invalid_argument("use --wsl DISTRO --worker COMMAND together and alone");
        auto result = pty::run_wsl_worker(args["wsl"].as<str>(), args["worker"].as<str>());
        if (!result) throw std::system_error(result.error());
        return *result;
    }
#endif
    initialize_network();
    if (args.count("local")) {
        if (args.arguments().size() != 1) throw std::invalid_argument("--local takes no SSH options");
        auto created = pty::start_local({args["local"].as<str>()});
        if (!created) throw std::system_error(created.error());
        csio::io_context context;
        int result = serve(context, **created);
        if (auto closed = (*created)->close(); !closed) throw std::system_error(closed.error());
        return result;
    }
    ssh_options client;
    parse_ssh(client, args);
    client.reconnect = false;
    return with_ssh(client, [](auto &context, auto &, ssh_session ssh, bool &) {
        try {
            remote_session remote(ssh);
            return serve(context, remote);
        } catch (const std::exception &e) {
            std::cerr << e.what() << '\n';
            return 1;
        }
    });
} catch (const std::exception &e) { std::cerr << e.what() << '\n'; return 1; }
