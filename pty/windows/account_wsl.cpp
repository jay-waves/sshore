#include "wire.hpp"
#include "client_io.hpp"
#include "ssh_client.hpp"
#include <windows.h>
#include <algorithm>
#include <array>
#include <iostream>
#include <stdexcept>

using namespace ssho;

namespace pty {
int account_stream(ssh_session ssh, int port) {
    channel_ptr channel(nullptr, ssh_channel_free);
    if (port) {
        channel.reset(ssh_channel_new(ssh));
        if (!channel || ssh_channel_open_forward(channel.get(), "127.0.0.1", port, "127.0.0.1", 0) != SSH_OK)
            throw std::runtime_error(ssh_get_error(ssh));
    } else {
        channel = execute(ssh, "ssho-shell");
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
        if (!progress && ssh_channel_is_eof(ch)) {
            if (port) return 0;
            auto exit = channel_exit(ch);
            if (!exit) throw std::system_error(exit.error());
            if (exit->exited) return exit->status.value_or(255);
            Sleep(1);
            continue;
        }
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
} // namespace pty
