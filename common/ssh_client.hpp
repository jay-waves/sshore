#pragma once
#include "coroutines.hpp"
#include "ssh_fwd.hpp"
#include <boost/corosio/tcp_socket.hpp>
#include <cxxopts.hpp>
#include <functional>

namespace ssho {
struct ssh_options {
    str host, port, user, pin, host_key_alias;
    bool reconnect{true};
    vec<str> identities, known_hosts;
};
using ssh_handler = std::function<int(csio::io_context &, csio::tcp_socket &, ssh_session, bool &)>;
bool parse_port(std::string_view, u16 *);
void add_ssh_options(cxxopts::Options &);
void parse_ssh(ssh_options &, const cxxopts::ParseResult &);
using channel_ptr = box<ssh_channel_struct, void (*)(ssh_channel_struct *)>;
channel_ptr execute(ssh_session, const char *command);
inline constexpr int transport_lost = -1000;
void initialize_network();
int with_ssh(const ssh_options &, ssh_handler, bool (*stopped)() = nullptr);
}
