#include "ssh_client.hpp"
#include "ssh_channel_stream.hpp"
#include "stdio_stream.hpp"
#include "tunnel_client.hpp"
#include "tunnel_server.hpp"
#include <boost/capy/io/read.hpp>
#include <boost/corosio/timeout.hpp>
#include <chrono>
#include <initializer_list>
#ifndef _WIN32
#include <unistd.h>
#endif
#ifdef _WIN32
#include "tunnel_wsl_windows.hpp"
#endif

namespace {
struct client : ssh_options {
    ssho::str worker;
    ssho::tunnel_client_config capture;
};

int forward(auto &context, auto &transport, const client &client) {
    return execute(context, ssho::run_tunnel_client(context, transport, client.capture));
}

// The capture side opens Yamux streams regardless of who initiated SSH.
// Consume exactly one readiness byte so a coalesced first frame stays intact.
ssho::task<ssho::results<>> reverse_session(csio::io_context &context,
                                            ssho::ssh_channel_stream &transport,
                                            ssho::tunnel_target target) {
    char ready{};
    auto [error, count] = co_await csio::timeout(
        capy::read(transport, capy::mutable_buffer(&ready, 1)), std::chrono::seconds(30));
    if (error || count != 1 || ready != 'R')
        co_return {error ? error : std::make_error_code(std::errc::protocol_error)};
    if (!(std::cout << "READY\n" << std::flush))
        co_return {std::make_error_code(std::errc::broken_pipe)};
    co_return co_await ssho::run_tunnel_server(context, transport, std::move(target));
}

int run_client(const client &client, const std::string &command,
               const ssho::tunnel_target *reverse = nullptr) {
    return with_ssh(client, [&](auto &context, auto &socket, ssh_session session) {
        std::unique_ptr<ssh_channel_struct, decltype(&ssh_channel_free)> channel(
            ssh_channel_new(session), ssh_channel_free);
        if (!channel || ssh_channel_open_session(channel.get()) ||
            ssh_channel_request_exec(channel.get(), command.c_str()))
            throw std::runtime_error("Cannot start remote ssho-tunnel");
        ssh_set_blocking(session, 0);
        ssho::ssh_channel_stream transport(socket, session, channel.get());
        int status = reverse ? execute(context, reverse_session(context, transport, *reverse))
                             : forward(context, transport, client);
        ssh_set_blocking(session, 1);
        constexpr long timeout = 5;
        set_option(session, SSH_OPTIONS_TIMEOUT, &timeout);
        ssh_channel_send_eof(channel.get());
        ssh_channel_close(channel.get());
        uint32_t code{};
        if (ssh_channel_get_exit_state(channel.get(), &code, nullptr, nullptr) != SSH_OK || code)
            status = 1;
        return status;
    });
}

int run(int argc, char **argv) {
    cxxopts::Options options("ssho-tunnel", "Run a TCP or UDP tunnel");
    options.add_options()("h,help", "Show help")("mode", "client, reverse, capture-v1 or server",
                                                 cxxopts::value<std::string>())(
        "target-host", "Destination IPv4", cxxopts::value<std::string>())(
        "target-port", "Destination TCP port",
        cxxopts::value<std::string>())("stdio", "Yamux over stdin/stdout")(
        "ready", "Server: write a readiness byte before Yamux");
#ifdef _WIN32
    options.add_options("client")("wsl", "Registered WSL distribution", cxxopts::value<std::string>());
#endif
    add_ssh_options(options);
    options.add_options("client")("local-port", "Loopback TCP port",
                                                                cxxopts::value<std::string>())(
        "divert-ip", "Virtual IPv4 address captured by WinDivert", cxxopts::value<std::string>())(
        "virtual-ip", "Virtual IPv4 address imported by Linux eBPF", cxxopts::value<std::string>())(
        "cgroup-path", "Linux cgroup v2 path for eBPF hooks",
        cxxopts::value<std::string>())("protocol", "Captured transport: tcp, udp, dns or quic",
                                       cxxopts::value<std::string>()->default_value("dns"))(
        "remote-worker", "Remote executable",
        cxxopts::value<std::string>()->default_value("ssho-tunnel"));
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
    auto required = [&](const std::string &name) {
        if (!args.count(name) || args[name].as<std::string>().empty())
            throw std::invalid_argument("Missing --" + name);
        return args[name].as<std::string>();
    };
    auto port = [&](const std::string &name, bool allow_zero = false) {
        uint16_t number;
        const auto text = required(name);
        if (allow_zero && text == "0")
            return uint16_t{0};
        if (!parse_port(text, &number))
            throw std::invalid_argument("Invalid --" + name);
        return number;
    };
    const auto mode = required("mode");
    const bool capture = mode == "capture-v1";
    const bool reverse = mode == "reverse";
    const bool server = mode == "server";
    if (!capture && !reverse && !server && mode != "client")
        throw std::invalid_argument("Invalid --mode");

    auto allow_only = [&](std::initializer_list<std::string_view> keys) {
        for (const auto &arg : args.arguments()) {
            if (arg.key() != "mode" && arg.key() != "protocol" &&
                std::find(keys.begin(), keys.end(), arg.key()) == keys.end())
                throw std::invalid_argument("Invalid " + mode + " option --" + arg.key());
        }
    };
    client client{};
    auto &config = client.capture;
    const auto protocol = args["protocol"].as<std::string>();
    if (protocol == "tcp")
        config.protocol_mask = 1;
    else if (protocol == "udp" || protocol == "quic")
        config.protocol_mask = 2;
    else if (protocol != "dns")
        throw std::invalid_argument("Invalid --protocol");
    config.low_latency = protocol == "quic";

    auto ipv4 = [&](const std::string &key) {
        in_addr addr{};
        const auto text = required(key);
        if (inet_pton(AF_INET, text.c_str(), &addr) != 1)
            throw std::invalid_argument("Expected IPv4 for --" + key);
        return ntohl(addr.s_addr);
    };
    std::string target;
    if (!capture) {
        const auto ip = ipv4("target-host");
        if (!ip || ip == 0xffffffffu || (ip >> 16) == 0x7f09 ||
            (ip >> 16) == 0xa9fe || (ip >> 28) == 0xe)
            throw std::invalid_argument("Invalid tunnel target");
        target = args["target-host"].as<std::string>();
        if (args.count("target-port"))
            config.target_port = port("target-port");
    }
    if (capture || reverse || args.count("virtual-ip")) {
        const auto ip = ipv4("virtual-ip");
        if ((ip >> 16) != 0x7f09 || !(ip & 0xffff) || (ip & 0xffff) == 0xffff)
            throw std::invalid_argument("Expected a virtual address in 127.9.0.0/16");
        config.virtual_ip = {127, 9, ssho::u8(ip >> 8), ssho::u8(ip)};
    }
    if (server || capture) {
        if (capture) {
            allow_only({"stdio", "virtual-ip"});
#ifndef _WIN32
            // The SSH account owns the scope. Never take a cgroup path from the peer.
            config.cgroup_path = "/sys/fs/cgroup/user.slice/user-" + std::to_string(getuid()) + ".slice";
            config.ready = "R";
#else
            throw std::invalid_argument("Reverse capture requires a Linux host");
#endif
        } else {
            allow_only({"stdio", "ready", "target-host", "target-port"});
        }
        if (!args["stdio"].as<bool>())
            throw std::invalid_argument("Missing --stdio");
    } else {
        if (args.count("stdio") || args.count("ready"))
            throw std::invalid_argument("Unexpected stdio option");
#ifdef _WIN32
        if (args.count("wsl")) {
            if (reverse)
                throw std::invalid_argument("Reverse capture requires SSH");
            allow_only({"wsl", "target-host", "target-port", "local-port", "divert-ip", "remote-worker"});
        } else
#endif
            parse_ssh(client, args, required, port);
        if (reverse) {
            if (args.count("local-port") || args.count("divert-ip") || args.count("cgroup-path") ||
                args.count("target-port"))
                throw std::invalid_argument("Unexpected reverse tunnel option");
        } else {
            config.listener_port = port("local-port", true);
            config.ready = "READY\n";
#ifdef _WIN32
            if (args.count("virtual-ip") || args.count("cgroup-path"))
                throw std::invalid_argument("Linux capture options on Windows");
            if (args.count("divert-ip"))
                config.divert_ip = htonl(ipv4("divert-ip"));
#else
            if (args.count("divert-ip"))
                throw std::invalid_argument("WinDivert requires Windows");
            if (args.count("virtual-ip"))
                config.cgroup_path = required("cgroup-path");
            else if (args.count("cgroup-path"))
                throw std::invalid_argument("--cgroup-path requires --virtual-ip");
#endif
        }
        client.worker = args["remote-worker"].as<std::string>();
        if (client.worker.empty() || client.worker.find_first_not_of(
                "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./:-\\") != std::string::npos)
            throw std::invalid_argument("Invalid --remote-worker");
    }

    winsock winsock;
#ifdef _WIN32
    _setmode(1, _O_BINARY);
    if (!winsock.ok)
        throw std::runtime_error("winsock initialization failed");
#endif
#ifdef _WIN32
    if (mode == "client" && args.count("wsl")) {
        const auto worker = args.count("remote-worker") ? client.worker : "/usr/lib/ssho/ssho-tunnel";
        ssho::wsl_tunnel guest(required("wsl"), worker, target);
        csio::io_context context{1};
        ssho::stdio_stream transport(guest.input(), guest.output());
        const int status = forward(context, transport, client);
        guest.check_exit();
        return status;
    }
#endif
    ssho::tunnel_target destination{target, config.target_port, config.protocol_mask};
    if (reverse) {
        const auto worker = args.count("remote-worker") ? client.worker : "/usr/lib/ssho/ssho-tunnel";
        // The target address remains local. Only parsed values reach the remote shell.
        return run_client(client, worker + " --mode capture-v1 --stdio --virtual-ip " +
                          args["virtual-ip"].as<std::string>() + " --protocol " + protocol, &destination);
    }
    if (mode == "client")
        return run_client(client, client.worker + " --mode server --stdio --target-host " + target);
    if (!ssho::configure_binary_stdio())
        throw std::runtime_error("Cannot configure binary stdio");
    csio::io_context context{1};
    ssho::stdio_stream transport;
    if (capture)
        return forward(context, transport, client);
    if (args["ready"].as<bool>())
        std::cout << "R" << std::flush;
    return execute(context, ssho::run_tunnel_server(context, transport, std::move(destination)));
}

} // namespace

int main(int argc, char **argv) {
    spdlog::set_default_logger(spdlog::stderr_color_mt("tunnel"));
    try {
        return run(argc, argv);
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
