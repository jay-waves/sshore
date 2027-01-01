#pragma once
#include "types.hpp"
#include <functional>

namespace boost::corosio { class io_context; }
namespace cxxopts { class Options; class ParseResult; }

namespace ssho {
class ssh_channel_stream;
struct ssh_options {
    str host, port, user;
    bool publickey{};
    bool reconnect{true};
    vec<str> pins;
};
using ssh_handler = std::function<int(boost::corosio::io_context &, ssh_channel_stream &, bool &)>;
bool parse_port(std::string_view, u16 *);
void add_ssh_options(cxxopts::Options &);
void parse_ssh(ssh_options &, const cxxopts::ParseResult &);
inline constexpr int transport_lost = -1000;
void initialize_network();
int with_ssh(const ssh_options &, const str &command, ssh_handler, bool (*stopped)() = nullptr);
}
