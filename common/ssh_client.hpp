#pragma once
#include "coroutines.hpp"
#include "ssh_channel_stream.hpp"
#include <cxxopts.hpp>
#include <functional>

namespace ssho {
struct ssh_options {
    str host, port, user;
    bool publickey{};
    bool reconnect{true};
    vec<str> pins;
};
using ssh_handler = std::function<int(csio::io_context &, ssh_channel_stream &, bool &)>;
bool parse_port(std::string_view, u16 *);
void add_ssh_options(cxxopts::Options &);
void parse_ssh(ssh_options &, const cxxopts::ParseResult &);
inline constexpr int transport_lost = -1000;
void initialize_network();
bool configure_ssh_session(ssh_session, csio::tcp_socket &);
int with_ssh(const ssh_options &, const str &command, ssh_handler, bool (*stopped)() = nullptr);
}
