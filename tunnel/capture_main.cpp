#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "tunnel_main.hpp"
#include "tunnel_client.hpp"
#include "byte_order.hpp"
#include "tunnel_pool.hpp"
#ifdef _WIN32
#include "tunnel_wsl_windows.hpp"
#endif

namespace ssho {
cxxopts::Options tunnel_options_for_role() {
    cxxopts::Options options("ssho-capture", "Capture traffic for a tunnel");
    options.add_options()("local-port", "Loopback TCP port", cxxopts::value<str>());
#ifdef _WIN32
    options.add_options()("wsl", "Registered distribution", cxxopts::value<str>())(
        "divert-ip", "WinDivert IPv4 address", cxxopts::value<str>());
#else
    options.add_options()("cgroup-path", "Linux cgroup v2 path", cxxopts::value<str>());
#endif
    return options;
}

int serve_tunnel(const tunnel_options &options) {
    const auto &args = options.args;
    tunnel_client_config config;
    config.protocol_mask = options.mask;
    config.low_latency = options.protocol == "quic";
    tunnel_pool pool;
    u32 slot = 0;
    if (args.count("resource")) {
        const u32 pinned = args.count("virtual-ip") ? options.virtual_ip() & 0xffff : 0;
        slot = pool.acquire(options.resource(), options.mask, pinned);
    }
#ifndef _WIN32
    if (slot || args.count("stdio") || args.count("virtual-ip")) {
        const auto ip = slot ? 0x7f090000u | slot : options.virtual_ip();
        config.virtual_ip = {127, 9, u8(ip >> 8), u8(ip)};
    }
    if (args.count("stdio")) {
        options.only({"stdio", "virtual-ip", "resource"});
        // The SSH peer cannot choose another account's cgroup.
        config.cgroup_path = "/sys/fs/cgroup/user.slice/user-" + std::to_string(getuid()) + ".slice";
        config.ready = "R";
        if (slot) {
            config.ready.push_back(char(slot >> 8));
            config.ready.push_back(char(slot));
        }
        csio::io_context context{1};
        stdio_stream transport;
        return run(context, run_tunnel_client(context, transport, config));
    }
    if (slot || args.count("virtual-ip"))
        config.cgroup_path = options.required("cgroup-path");
    else if (args.count("cgroup-path"))
        throw std::invalid_argument("--cgroup-path requires --virtual-ip");
#else
    if (args.count("stdio") || args.count("virtual-ip"))
        throw std::invalid_argument("Remote capture requires Linux");
    if (slot)
        config.divert_ip = byte_order<std::endian::big>(0x7f090000u | slot);
    else if (args.count("divert-ip"))
        config.divert_ip = byte_order<std::endian::big>(options.ipv4("divert-ip"));
#endif
    config.listener_port = options.port("local-port", true);
    config.ready = slot ? "READY " + tunnel_ip(slot) + "\n" : "READY\n";
    const auto target = options.target();
    if (args.count("target-port"))
        config.target_port = options.port("target-port");
#ifdef _WIN32
    if (args.count("wsl")) {
        options.only({"wsl", "resource", "target-host", "local-port", "divert-ip", "remote-worker", "target-port"});
        wsl_tunnel guest(options.required("wsl"), options.worker("/usr/lib/ssho/ssho-forward"),
                         target, options.protocol);
        csio::io_context context{1};
        stdio_stream transport(guest.input(), guest.output());
        const auto status = run(context, run_tunnel_client(context, transport, config));
        guest.check_exit();
        return status;
    }
#endif
    auto command = options.worker("ssho-forward") + " --stdio --ready --target-host " + target +
                   " --protocol " + options.protocol;
    return options.connect(command, [&](auto &context, auto &channel, bool &announced) {
        config.announced = &announced;
        return run(context, after_peer_ready(channel, false, [&](u32) {
            return run_tunnel_client(context, channel, config);
        }));
    });
}
} // namespace ssho
