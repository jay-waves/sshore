#include "session.hpp"
#include "ssh_client.hpp"
#include <boost/corosio/delay.hpp>
#include <libssh/libssh.h>
#include <spdlog/sinks/stdout_color_sinks.h>
#include <spdlog/spdlog.h>
#include <windows.h>
#include <fcntl.h>
#include <io.h>
#include <iostream>

using namespace ssho;

void emit(std::string_view data) {
    DWORD n;
    if (!WriteFile(GetStdHandle(STD_OUTPUT_HANDLE), data.data(), DWORD(data.size()), &n, nullptr)
        || n != data.size())
        std::_Exit(1);
}

namespace {
struct remote_session final : session {
    channel_ptr channel;
    explicit remote_session(ssh_session ssh) : channel(ssh_channel_new(ssh), ssh_channel_free) {
        auto ch = channel.get();
        if (!ch || ssh_channel_open_session(ch) != SSH_OK ||
            ssh_channel_request_pty_size(ch, "xterm-256color", 80, 24) != SSH_OK ||
            ssh_channel_request_shell(ch) != SSH_OK)
            throw std::runtime_error(ssh_get_error(ssh));
    }

    void send(std::string_view data) override {
        while (!data.empty()) {
            int n = ssh_channel_write(channel.get(), data.data(), uint32_t(data.size()));
            if (n <= 0)
                throw std::runtime_error("SSH write failed");
            data.remove_prefix(n);
        }
    }
    void resize(short x, short y) override {
        if (ssh_channel_change_pty_size(channel.get(), x, y) != SSH_OK)
            throw std::runtime_error("SSH resize failed");
    }
    std::optional<int> poll() override {
        auto ch = channel.get();
        char data[32768];
        for (int stream : {0, 1}) {
            int n = ssh_channel_read_nonblocking(ch, data, sizeof(data), stream);
            if (n > 0) {
                emit({data, size_t(n)});
                return {};
            }
            if (n == SSH_ERROR)
                throw std::runtime_error("SSH read failed");
        }
        if (!ssh_channel_is_eof(ch))
            return {};
        ssh_channel_close(ch);
        uint32_t status{};
        return ssh_channel_get_exit_state(ch, &status, nullptr, nullptr) == SSH_OK ? int(status) : 1;
    }
};

unsigned number(const char *p) {
    return (unsigned(uint8_t(p[0])) << 8) | uint8_t(p[1]);
}

task<void> pump(session &pty, int &status) {
    auto input = GetStdHandle(STD_INPUT_HANDLE);
    std::string pending;
    for (;;) {
        if (auto code = pty.poll()) {
            status = *code;
            co_return;
        }
        DWORD available;
        if (!PeekNamedPipe(input, nullptr, 0, nullptr, &available, nullptr)) {
            if (GetLastError() != ERROR_BROKEN_PIPE || !pending.empty())
                throw std::runtime_error("expected complete frames on stdin pipe");
            co_return;
        }
        if (!available) {
            auto [error] = co_await csio::delay(std::chrono::milliseconds(5));
            if (error) throw std::system_error(error);
            continue;
        }
        char buf[8192];
        DWORD n;
        if (!ReadFile(input, buf, sizeof(buf), &n, nullptr))
            throw std::runtime_error("stdin read failed");
        pending.append(buf, n);
        std::string_view rest(pending);
        while (rest.size() >= 3) {
            unsigned length = number(rest.data() + 1);
            if (rest[0] != 'D' && !(rest[0] == 'R' && length == 4))
                throw std::runtime_error("invalid frame");
            if (rest.size() < 3 + length)
                break;
            auto payload = rest.substr(3, length);
            if (rest[0] == 'D')
                pty.send(payload);
            else {
                auto x = number(payload.data()), y = number(payload.data() + 2);
                if (!x || !y || x > 32767 || y > 32767)
                    throw std::runtime_error("invalid size");
                pty.resize(short(x), short(y));
            }
            rest.remove_prefix(3 + length);
        }
        pending.erase(0, pending.size() - rest.size());
    }
}

int serve(csio::io_context &context, session &pty) {
    int status = 0;
    auto operation = [&]() -> task<results<>> {
        try {
            co_await pump(pty, status);
        } catch (const std::exception &e) {
            std::cerr << e.what() << '\n';
            status = 1;
        }
        co_return {error_code{}};
    };
    return ssho::run(context, operation()) ? 1 : status;
}
}

int main(int argc, char **argv) try {
    cxxopts::Options options("ssho-pty", "Pipe worker. Use --local or SSH client options.");
    options.add_options()("local", "UTF-8 Windows command line", cxxopts::value<std::string>())
                         ("help", "Show help");
    add_ssh_options(options);
    auto args = options.parse(argc, argv);
    if (args.count("help")) {
        std::cout << options.help();
        return 0;
    }
    if (!args.unmatched().empty())
        throw std::invalid_argument("unexpected argument");
    spdlog::set_default_logger(spdlog::stderr_color_mt("pty"));
    initialize_network();
    if (args.count("local")) {
        if (args.arguments().size() != 1)
            throw std::invalid_argument("--local takes no SSH options");
        csio::io_context context;
        auto pty = start_local(args["local"].as<str>());
        return serve(context, *pty);
    }
    ssh_options client;
    parse_ssh(client, args);
    client.reconnect = false;
    // Authentication reads one line through std::cin. Leave subsequent frames on the pipe.
    _setmode(_fileno(stdin), _O_BINARY);
    setvbuf(stdin, nullptr, _IONBF, 0);
    return with_ssh(client, [](auto &context, auto &, ssh_session ssh, bool &) {
        remote_session pty(ssh);
        return serve(context, pty);
    });
} catch (const std::exception &e) {
    std::cerr << e.what() << '\n';
    return 1;
}
