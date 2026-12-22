#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "tunnel_main.hpp"
#include "tunnel_client.hpp"
#include "byte_order.hpp"
#include "tunnel_pool.hpp"
#ifdef _WIN32
#include "windows/pipe.hpp"
#include "windows/vsock_stream.hpp"
#include "windows/wsl.hpp"
#endif

namespace ssho {
cxxopts::Options tunnel_options_for_role() {
    cxxopts::Options options("ssho-capture", "Capture traffic for a tunnel");
    options.add_options()("target-port", "Destination TCP port", cxxopts::value<str>())
                         ("local-port", "Loopback TCP port", cxxopts::value<str>());
#ifdef _WIN32
    options.add_options()("daemon-port", "Guest daemon TCP port", cxxopts::value<str>())(
        "wsl", "Registered distribution", cxxopts::value<str>())(
        "divert-ip", "WinDivert IPv4 address", cxxopts::value<str>())(
        "worker", "WSL forwarder path", cxxopts::value<str>()->default_value("/usr/lib/ssho/ssho-forward"));
#endif
    return options;
}

int serve_tunnel(const tunnel_options &options) {
    const auto &args = options.args;
    tunnel_client_config config;
    if (options.peer) {
#ifdef _WIN32
        throw std::invalid_argument("Remote capture requires Linux");
#else
        csio::io_context context{1};
        stdio_stream transport;
        return run(context, run_tunnel_client(context, transport, config));
#endif
    }
#ifdef _WIN32
    if (args.count("daemon-port")) {
        if (!args.count("wsl") || args.count("protocol"))
            throw std::invalid_argument("use --daemon-port PORT with --wsl DISTRO");
        options.only({"wsl", "worker", "daemon-port"});
        config.daemon_flows = true;
        config.target_port = options.port("daemon-port");
        config.setup.profile = 1;
        config.setup.target = 0x7f000001;
    } else
#endif
    {
        config.setup.profile = options.profile;
        config.setup.target = options.target();
        config.listener_port = options.port("local-port", true);
    }
    tunnel_pool pool;
    u32 slot = 0;
    if (args.count("resource")) {
        const u32 pinned = args.count("virtual-ip") ? options.virtual_ip() & 0xffff : 0;
        slot = pool.acquire(options.resource(), config.setup.mask(), pinned);
    }
#ifndef _WIN32
    if (slot || args.count("virtual-ip")) {
        const auto ip = slot ? 0x7f090000u | slot : options.virtual_ip();
        config.virtual_ip = {127, 9, u8(ip >> 8), u8(ip)};
    }
#else
    if (args.count("virtual-ip"))
        throw std::invalid_argument("Remote capture requires Linux");
    if (slot)
        config.divert_ip = byte_order<std::endian::big>(0x7f090000u | slot);
    else if (args.count("divert-ip"))
        config.divert_ip = byte_order<std::endian::big>(options.ipv4("divert-ip"));
#endif
    config.setup.slot = u16(slot);
    if (args.count("target-port"))
        config.target_port = options.port("target-port");
#ifdef _WIN32
    if (args.count("wsl")) {
        if (!config.daemon_flows)
            options.only({"wsl", "worker", "resource", "target-host", "local-port", "divert-ip", "target-port"});
        auto worker = args["worker"].as<str>();
        if (!worker.starts_with('/') || worker.find_first_of("'\r\n") != str::npos)
            throw std::invalid_argument("expected an absolute WSL worker path without quotes");
        auto launched = windows::redirect_stdio([&](HANDLE in, HANDLE out, HANDLE err) {
            return wsl::launch(options.required("wsl"), "'" + worker + "' --vsock", in, out, err);
        });
        if (!launched) throw std::system_error(launched.error(), "launch ssho-forward");
        auto &[guest, io] = *launched;
        auto stop = wil::scope_exit([&] {
            io = {};
            if (WaitForSingleObject(guest.get(), 2000) == WAIT_TIMEOUT)
                TerminateProcess(guest.get(), 1);
        });
        csio::io_context context{1};
        auto socket = vsock::connect_guest(io.read.get());
        if (!socket) throw std::system_error(socket.error(), "connect to WSL forwarder");
        vsock_stream transport(std::move(*socket));
        const auto status = run(context, run_tunnel_client(context, transport, config));
        DWORD code{};
        THROW_IF_WIN32_BOOL_FALSE(GetExitCodeProcess(guest.get(), &code));
        if (code != STILL_ACTIVE && code != 0)
            throw std::runtime_error("WSL worker exited with code " + std::to_string(code));
        return status;
    }
    if (args.count("worker")) throw std::invalid_argument("--worker requires --wsl");
#endif
    return options.connect("ssho-forward", [&](auto &context, auto &channel, bool &announced) {
        config.announced = &announced;
        return run(context, run_tunnel_client(context, channel, config));
    });
}
} // namespace ssho
