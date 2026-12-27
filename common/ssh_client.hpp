#pragma once
#include "coroutines.hpp"
#include "ssh_fwd.hpp"
#include <boost/corosio/tcp_socket.hpp>
#include <cxxopts.hpp>
#include <functional>

namespace ssho {
struct ssh_options {
    str host, port, user, algorithms;
    bool publickey{};
    bool reconnect{true};
    vec<str> pins;
};
using ssh_handler = std::function<int(csio::io_context &, csio::tcp_socket &, ssh_session, bool &)>;
bool parse_port(std::string_view, u16 *);
void add_ssh_options(cxxopts::Options &);
void parse_ssh(ssh_options &, const cxxopts::ParseResult &);
inline constexpr int transport_lost = -1000;
// Positive byte count, zero for would-block, negative for EOF or failure.
inline constexpr int channel_eof = -2;
int ssh_receive(ssh_session, void *, u32);
int ssh_send(ssh_session, const void *, u32);
bool ssh_pending(ssh_session);
int ssh_finish(ssh_session, int status);
bool wait_ssh(ssh_session, bool write, int timeout);
void initialize_network();
int with_ssh(const ssh_options &, const str &command, ssh_handler, bool (*stopped)() = nullptr);
}
