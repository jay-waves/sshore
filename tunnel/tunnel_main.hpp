#pragma once

#include <fcntl.h>
#include <initializer_list>
#include <string_view>
#include "ssh_client.hpp"
#include "ssh_channel_stream.hpp"
#include "stdio_stream.hpp"
#include <iostream>
#include <boost/capy/io/read.hpp>
#include <boost/corosio/timeout.hpp>
#include <chrono>

namespace ssho {
// Consume only the readiness byte. A Yamux frame may already follow it.
template <class Start>
task<results<>> after_peer_ready(ssh_channel_stream &transport, Start start) {
    char ready{};
    auto [error, count] = co_await csio::timeout(
        capy::read(transport, capy::mutable_buffer(&ready, 1)), std::chrono::seconds(30));
    if (error || count != 1 || ready != 'R')
        co_return {error ? error : std::make_error_code(std::errc::protocol_error)};
    co_return co_await start();
}

struct tunnel_options {
    const cxxopts::ParseResult &args;
    str protocol;
    u8 mask;
    str required(const str &) const;
    u16 port(const str &, bool allow_zero = false) const;
    u32 ipv4(const str &) const;
    str target() const;
    u32 virtual_ip() const;
    str worker(str fallback) const;
    void only(std::initializer_list<std::string_view>) const;

    int connect(const str &command, auto handler) const {
        ssh_options ssh;
        parse_ssh(ssh, args);
        return with_ssh(ssh, [&](auto &context, auto &socket, ssh_session session, bool &announced) {
            ssh_channel_stream channel(socket, session, command);
            return channel.finish(handler(context, channel, announced));
        });
    }
};

cxxopts::Options tunnel_options_for_role();
int serve_tunnel(const tunnel_options &);
} // namespace ssho
