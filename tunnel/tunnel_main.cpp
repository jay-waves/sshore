#include "ssh_client.hpp"
#include "ssh_channel_stream.hpp"
#include "stdio_stream.hpp"
#include "tunnel_client.hpp"
#include "tunnel_server.hpp"
#ifdef _WIN32
#include "tunnel_wsl_windows.hpp"
#endif

namespace {
struct client : ssh_options {
    ssho::str worker, cgroup;
    ssho::u16 local_port = 0, target_port = 0;
    ssho::u32 divert_ip = 0;
    ssho::arr<ssho::u8, 4> virtual_ip{};
    ssho::u8 protocol_mask = 3;
};

int forward(auto &context, auto &transport, const client &client) {
    ssho::tunnel_client_config tunnel_config;
    tunnel_config.listener_port = client.local_port;
    tunnel_config.target_port = client.target_port;
    tunnel_config.divert_ip = client.divert_ip;
    tunnel_config.cgroup_path = client.cgroup;
    tunnel_config.virtual_ip = client.virtual_ip;
    tunnel_config.protocol_mask = client.protocol_mask;
    tunnel_config.report_ready = true;
    return execute(context, ssho::run_tunnel_client(context, transport, std::move(tunnel_config)));
}

int run_client(const client &client, const std::string &destination) {
    return with_ssh(client, [&](auto &context, auto &socket, ssh_session session) {
        std::unique_ptr<ssh_channel_struct, decltype(&ssh_channel_free)> channel(
            ssh_channel_new(session), ssh_channel_free);
        const auto command = client.worker + " --mode server --stdio " + destination;
        if (!channel || ssh_channel_open_session(channel.get()) ||
            ssh_channel_request_exec(channel.get(), command.c_str()))
            throw std::runtime_error("Cannot start remote ssho-tunnel");
        ssh_set_blocking(session, 0);
        ssho::ssh_channel_stream transport(socket, session, channel.get());
        int status = forward(context, transport, client);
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
    options.add_options()("h,help", "Show help")("mode", "client or server",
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
    auto mode = required("mode");
    client client{};
    auto target = required("target-host");
    const auto target_port = args.count("target-port") ? port("target-port") : 0;
    in_addr address{};
    if (inet_pton(AF_INET, target.c_str(), &address) != 1)
        throw std::invalid_argument("Expected IPv4 for --target-host");
    if (mode == "server") {
        for (const auto &arg : args.arguments()) {
            auto key = arg.key();
            if (key != "mode" && key != "stdio" && key != "ready" &&
                key != "target-host" && key != "target-port")
                throw std::invalid_argument("Invalid server option --" + key);
        }
        if (!args["stdio"].as<bool>())
            throw std::invalid_argument("Missing --stdio");
    } else if (mode == "client") {
        if (args.count("stdio") || args.count("ready"))
            throw std::invalid_argument("--stdio and --ready require server mode");
#ifdef _WIN32
        if (args.count("wsl")) {
            for (const auto &arg : args.arguments()) {
                const auto key = arg.key();
                if (key != "mode" && key != "wsl" && key != "target-host" &&
                    key != "target-port" && key != "local-port" && key != "divert-ip" && key != "protocol" &&
                    key != "remote-worker")
                    throw std::invalid_argument("Invalid WSL option --" + key);
            }
        } else
#endif
            parse_ssh(client, args, required, port);
        client.local_port = port("local-port", true);
        client.target_port = target_port;
        if (args.count("divert-ip")) {
#ifdef _WIN32
            in_addr virtual_address{};
            const auto value = args["divert-ip"].as<std::string>();
            if (inet_pton(AF_INET, value.c_str(), &virtual_address) != 1)
                throw std::invalid_argument("Expected IPv4 for --divert-ip");
            std::memcpy(&client.divert_ip, &virtual_address, sizeof(client.divert_ip));
#else
            throw std::invalid_argument("--divert-ip is supported only on Windows");
#endif
        }
        if (args.count("virtual-ip")) {
#ifdef _WIN32
            throw std::invalid_argument("--virtual-ip is supported only on Linux");
#else
            in_addr virtual_address{};
            const auto value = args["virtual-ip"].as<std::string>();
            if (inet_pton(AF_INET, value.c_str(), &virtual_address) != 1)
                throw std::invalid_argument("Expected IPv4 for --virtual-ip");
            std::memcpy(client.virtual_ip.data(), &virtual_address, sizeof(virtual_address));
            client.cgroup = required("cgroup-path");
#endif
        } else if (args.count("cgroup-path")) {
            throw std::invalid_argument("--cgroup-path requires --virtual-ip");
        }
        const auto protocol = args["protocol"].as<std::string>();
        if (protocol == "tcp")
            client.protocol_mask = 1;
        else if (protocol == "udp" || protocol == "quic")
            client.protocol_mask = 2;
        else if (protocol == "dns")
            client.protocol_mask = 3;
        else
            throw std::invalid_argument("Invalid --protocol");
        client.worker = args["remote-worker"].as<std::string>();
        if (client.worker.empty() ||
            client.worker.find_first_not_of(
                "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./:-\\") !=
                std::string::npos)
            throw std::invalid_argument("Invalid --remote-worker");
    } else {
        throw std::invalid_argument("Expected --mode client or server");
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
    if (mode == "client")
        return run_client(client, "--target-host " + target);
    if (!ssho::configure_binary_stdio())
        throw std::runtime_error("Cannot configure binary stdio");
    csio::io_context context{1};
    if (args["ready"].as<bool>())
        std::cout << "R" << std::flush;
    return execute(context, ssho::run_tunnel_server(context, target, target_port));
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
