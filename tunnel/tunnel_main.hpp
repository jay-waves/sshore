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
#include <format>

namespace ssho {
inline str tunnel_ip(u32 slot) {
    return std::format("127.9.{}.{}", slot >> 8, slot & 255);
}

// Read exactly the negotiated prefix. Yamux may follow in the same SSH packet.
template <class Start>
task<results<>> after_peer_ready(ssh_channel_stream &transport, bool allocated, Start start) {
    arr<u8, 3> ready{};
    const usize size = allocated ? 3 : 1;
    auto [error, count] = co_await csio::timeout(
        capy::read(transport, capy::mutable_buffer(ready.data(), size)), std::chrono::seconds(30));
    const u32 slot = (u32(ready[1]) << 8) | ready[2];
    if (error || count != size || ready[0] != 'R' || (allocated && (!slot || slot == 65535)))
        co_return {error ? error : std::make_error_code(std::errc::protocol_error)};
    co_return co_await start(slot);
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
    str resource() const {
        auto key = required("resource");
        if (key.size() != 64 || key.find_first_not_of("0123456789abcdef") != str::npos)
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
