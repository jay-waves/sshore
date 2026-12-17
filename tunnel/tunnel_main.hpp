#pragma once

#include <fcntl.h>
#include <initializer_list>
#include <string_view>
#include "ssh_client.hpp"
#include "ssh_channel_stream.hpp"
#include "stdio_stream.hpp"
#include <iostream>

namespace ssho {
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
