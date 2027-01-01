#include "profile.hpp"
#include "tunnel_main.hpp"
#include "ssh_channel_stream.hpp"
#include "stdio_stream.hpp"
#include <cxxopts.hpp>
#include <format>
#include <boost/corosio/ipv4_address.hpp>
#include <spdlog/sinks/stdout_color_sinks.h>
#include <spdlog/spdlog.h>
#include <algorithm>
#include <fcntl.h>
#include <iostream>

namespace ssho {
int tunnel_options::connect(const str &command, const ssh_handler &handler) const {
    ssh_options ssh;
    parse_ssh(ssh, args);
    return with_ssh(ssh, command, [&](auto &context, auto &channel, bool &announced) {
        return channel.finish(handler(context, channel, announced));
    });
}

str tunnel_options::required(const str &key) const {
    if (!args.count(key) || args[key].as<str>().empty())
        throw std::invalid_argument(std::format("Missing --{}", key));
    return args[key].as<str>();
}

u32 tunnel_options::target() const {
    auto [error, address] = csio::make_ipv4_address(required("target-host"));
    if (error) throw std::invalid_argument("Expected IPv4 for --target-host");
    const auto ip = address.to_uint();
    if (!valid_target(ip))
        throw std::invalid_argument("Invalid tunnel target");
    return ip;
}

void tunnel_options::only(std::initializer_list<std::string_view> keys) const {
    for (const auto &arg : args.arguments())
        if (arg.key() != "protocol" && std::ranges::find(keys, arg.key()) == keys.end())
            throw std::invalid_argument(std::format("Unexpected --{}", arg.key()));
}

int run_tunnel(int argc, char **argv) {
    auto options = tunnel_options_for_role();
    add_ssh_options(options);
    options.add_options()("h,help", "Show help")(
        "target-host", "Destination IPv4", cxxopts::value<str>())(
        "resource", "Account tunnel resource key", cxxopts::value<str>())(
        "protocol", "tcp, udp, dns or quic", cxxopts::value<str>()->default_value("dns"));
    auto args = options.parse(argc, argv);
    if (args.count("help")) {
        std::cout << options.help() << '\n';
        return 0;
    }
    if (!args.unmatched().empty())
        throw std::invalid_argument("Unexpected argument");
    for (const auto &arg : args.arguments()) {
        if (args.count(arg.key()) > 1 && arg.key() != "host-key-sha256")
            throw std::invalid_argument(std::format("Duplicate --{}", arg.key()));
    }
    const auto protocol = args["protocol"].as<str>();
    const u8 profile = protocol == "tcp" ? 1 : protocol == "udp" ? 2 :
                       protocol == "dns" ? 3 : protocol == "quic" ? 4 : 0;
    if (!profile)
        throw std::invalid_argument("Invalid --protocol");
    worker_profile summary(SSHO_WORKER);
    initialize_network();
    if (!configure_binary_stdio(argc == 1))
        throw std::runtime_error("Cannot configure binary stdio");
    return serve_tunnel({args, profile, argc == 1});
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
