#include "ssh_channel_stream.hpp"
#include "ssh_client.hpp"
#include <algorithm>
#include <boost/capy/error.hpp>
#include <boost/corosio/delay.hpp>
#include <boost/corosio/wait_type.hpp>
#include <libssh/libssh.h>
#include <chrono>
#include <climits>

namespace ssho {
namespace {
auto execute(ssh_session session, const char *command) {
    std::unique_ptr<ssh_channel_struct, decltype(&ssh_channel_free)> channel(ssh_channel_new(session), ssh_channel_free);
    if (!channel || ssh_channel_open_session(channel.get()) != SSH_OK ||
        ssh_channel_request_exec(channel.get(), command) != SSH_OK)
        throw std::runtime_error("Cannot start remote SSH command");
    return channel;
}
} // namespace

std::string remote_hostname(ssh_session session) {
    auto channel = execute(session, "hostname");
    ssh_channel_send_eof(channel.get());
    std::string name;
    char buffer[256];
    for (;;) {
        int n = ssh_channel_read(channel.get(), buffer, sizeof buffer, 0);
        if (n < 0 || name.size() + n > sizeof buffer)
            throw std::runtime_error("Invalid remote hostname response");
        if (!n)
            break;
        name.append(buffer, n);
    }
    while (!name.empty() && (name.back() == '\r' || name.back() == '\n'))
        name.pop_back();
    if (name.empty() || name.find_first_not_of("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") != name.npos)
        throw std::runtime_error("Invalid remote hostname");
    return name;
}

ssh_channel_stream::ssh_channel_stream(csio::tcp_socket &socket, ssh_session session, const str &command)
    : socket_(socket), channel_(execute(session, command.c_str())) {
    ssh_set_blocking(session, 0);
}

int ssh_channel_stream::finish(int status) {
    auto channel = channel_.get();
    auto session = ssh_channel_get_session(channel);
    if (!ssh_is_connected(session) || (ssh_get_status(session) & (SSH_CLOSED | SSH_CLOSED_ERROR)))
        return transport_lost;
    ssh_set_blocking(session, 1);
    constexpr long timeout = 5;
    if (ssh_options_set(session, SSH_OPTIONS_TIMEOUT, &timeout) != SSH_OK)
        throw std::runtime_error(ssh_get_error(session));
    ssh_channel_send_eof(channel);
    ssh_channel_close(channel);
    uint32_t code{};
    if (ssh_channel_get_exit_state(channel, &code, nullptr, nullptr) != SSH_OK || code)
        return 1;
    return status;
}

// Corosio has a single wait operation per Windows socket. Only the
// reader may own it, even when libssh asks both paths to wait for input.
task<results<>> ssh_channel_stream::wait(bool reader) {
    const int flags = ssh_get_poll_flags(ssh_channel_get_session(channel_.get()));
    if (reader && !(flags & SSH_WRITE_PENDING)) {
        auto [error] = co_await socket_.wait(csio::wait_type::read);
        co_return {error};
    }
    auto [error] = co_await csio::delay(std::chrono::milliseconds(1));
    co_return {error};
}

task<results<std::size_t>> ssh_channel_stream::read(capy::mutable_buffer buffer) {
    if (!buffer.size())
        co_return {error_code{}, 0};
    const auto size = static_cast<uint32_t>(std::min<std::size_t>(buffer.size(), INT_MAX));
    for (;;) {
        auto count = ssh_channel_read_nonblocking(channel_.get(), buffer.data(), size, 0);
        if (count > 0)
            co_return {error_code{}, static_cast<std::size_t>(count)};
        if (count == SSH_EOF || ssh_channel_is_eof(channel_.get()))
            co_return {capy::error::eof, 0};
        if (count < 0 && count != SSH_AGAIN)
            co_return {std::make_error_code(std::errc::io_error), 0};
        auto [error] = co_await wait(true);
        if (error)
            co_return {error, 0};
    }
}

task<results<std::size_t>> ssh_channel_stream::write(capy::const_buffer buffer) {
    if (!buffer.size())
        co_return {error_code{}, 0};
    const auto size = static_cast<uint32_t>(std::min<std::size_t>(buffer.size(), INT_MAX));
    for (;;) {
        auto count = ssh_channel_write(channel_.get(), buffer.data(), size);
        if (count > 0)
            co_return {error_code{}, static_cast<std::size_t>(count)};
        if (count == SSH_EOF || ssh_channel_is_eof(channel_.get()))
            co_return {capy::error::eof, 0};
        if (count < 0 && count != SSH_AGAIN)
            co_return {std::make_error_code(std::errc::io_error), 0};
        auto [error] = co_await wait(false);
        if (error)
            co_return {error, 0};
    }
}

} // namespace ssho
