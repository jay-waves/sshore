#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "tunnel_main.hpp"
#include <boost/corosio/ipv4_address.hpp>
#include <spdlog/sinks/stdout_color_sinks.h>
#include <spdlog/spdlog.h>
#include <algorithm>
#include <fcntl.h>

namespace ssho {
str tunnel_options::required(const str &key) const {
    if (!args.count(key) || args[key].as<str>().empty())
        throw std::invalid_argument("Missing --" + key);
    return args[key].as<str>();
}

u16 tunnel_options::port(const str &key, bool allow_zero) const {
    auto text = required(key);
    if (allow_zero && text == "0")
        return 0;
    u16 value;
    if (!parse_port(text, &value))
        throw std::invalid_argument("Invalid --" + key);
    return value;
}

u32 tunnel_options::ipv4(const str &key) const {
    auto [error, address] = csio::make_ipv4_address(required(key));
    if (error)
        throw std::invalid_argument("Expected IPv4 for --" + key);
    return address.to_uint();
}

str tunnel_options::target() const {
    const auto ip = ipv4("target-host");
    if (!ip || ip == 0xffffffffu || (ip >> 16) == 0x7f09 ||
        (ip >> 16) == 0xa9fe || (ip >> 28) == 0xe)
        throw std::invalid_argument("Invalid tunnel target");
    return required("target-host");
}

u32 tunnel_options::virtual_ip() const {
    const auto ip = ipv4("virtual-ip");
    if ((ip >> 16) != 0x7f09 || !(ip & 0xffff) || (ip & 0xffff) == 0xffff)
        throw std::invalid_argument("Expected a virtual address in 127.9.0.0/16");
    return ip;
}

str tunnel_options::worker(str fallback) const {
    if (!args.count("remote-worker"))
        return fallback;
    auto path = required("remote-worker");
    if (path.find_first_not_of("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./:-\\") != str::npos)
        throw std::invalid_argument("Invalid --remote-worker");
    return path;
}

void tunnel_options::only(std::initializer_list<std::string_view> keys) const {
    for (const auto &arg : args.arguments())
        if (arg.key() != "protocol" && std::ranges::find(keys, arg.key()) == keys.end())
            throw std::invalid_argument("Unexpected --" + arg.key());
}

int run_tunnel(int argc, char **argv) {
    auto options = tunnel_options_for_role();
    add_ssh_options(options);
    options.add_options()("h,help", "Show help")("stdio", "Yamux over stdin/stdout")(
        "target-host", "Destination IPv4", cxxopts::value<str>())(
        "target-port", "Destination TCP port", cxxopts::value<str>())(
        "resource", "Account tunnel resource key", cxxopts::value<str>())(
        "virtual-ip", "Virtual IPv4 address", cxxopts::value<str>())(
        "protocol", "tcp, udp, dns or quic", cxxopts::value<str>()->default_value("dns"))(
        "remote-worker", "Remote executable", cxxopts::value<str>());
    auto args = options.parse(argc, argv);
    if (args.count("help")) {
        std::cout << options.help() << '\n';
        return 0;
    }
    if (!args.unmatched().empty())
        throw std::invalid_argument("Unexpected argument");
    for (const auto &arg : args.arguments()) {
        if (args.count(arg.key()) > 1 && arg.key() != "known-hosts" && arg.key() != "identity-file")
            throw std::invalid_argument("Duplicate --" + arg.key());
    }
    const auto protocol = args["protocol"].as<str>();
    u8 mask = 3;
    if (protocol == "tcp")
        mask = 1;
    else if (protocol == "udp" || protocol == "quic")
        mask = 2;
    else if (protocol != "dns")
        throw std::invalid_argument("Invalid --protocol");
    initialize_network();
    if (args.count("stdio")) {
        if (!configure_binary_stdio())
            throw std::runtime_error("Cannot configure binary stdio");
    }
#ifdef _WIN32
    else
        _setmode(1, _O_BINARY);
#endif
    return serve_tunnel({args, protocol, mask});
}
} // namespace ssho

int main(int argc, char **argv) {
    spdlog::set_default_logger(spdlog::stderr_color_mt("tunnel"));
    try {
        return ssho::run_tunnel(argc, argv);
    } catch (const cxxopts::exceptions::exception &error) {
        spdlog::error("{}", error.what());
    } catch (const std::invalid_argument &error) {
        spdlog::error("{}", error.what());
    } catch (const std::exception &error) {
        spdlog::error("{}", error.what());
        return 1;
    }
    return 2;
}
