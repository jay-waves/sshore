#pragma once

#include <initializer_list>
#include <string_view>
#include "ssh_client.hpp"
#include "tunnel_setup.hpp"
#include "ssh_channel_stream.hpp"
#include "stdio_stream.hpp"
#include <stdexcept>

namespace ssho {
struct tunnel_options {
    const cxxopts::ParseResult &args;
    u8 profile;
    bool peer;
    str required(const str &) const;
    u16 port(const str &, bool allow_zero = false) const;
    u32 ipv4(const str &) const;
    u32 target() const;
    u32 virtual_ip() const;
    str resource() const {
        auto key = required("resource");
        if (!valid_resource(key))
            throw std::invalid_argument("Invalid tunnel resource");
        return key;
    }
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
