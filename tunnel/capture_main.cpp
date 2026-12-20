#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "tunnel_main.hpp"
#include "tunnel_client.hpp"
#include "byte_order.hpp"
#include "tunnel_pool.hpp"
#ifdef _WIN32
#include "windows/pipe.hpp"
#include "windows/wsl.hpp"
#endif

namespace ssho {
cxxopts::Options tunnel_options_for_role() {
    cxxopts::Options options("ssho-capture", "Capture traffic for a tunnel");
    options.add_options()("target-port", "Destination TCP port", cxxopts::value<str>())
                         ("local-port", "Loopback TCP port", cxxopts::value<str>());
#ifdef _WIN32
    options.add_options()("wsl", "Registered distribution", cxxopts::value<str>())(
        "divert-ip", "WinDivert IPv4 address", cxxopts::value<str>());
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
    config.setup.profile = options.profile;
    config.setup.target = options.target();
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
    config.listener_port = options.port("local-port", true);
    config.setup.slot = u16(slot);
    if (args.count("target-port"))
        config.target_port = options.port("target-port");
#ifdef _WIN32
    if (args.count("wsl")) {
        options.only({"wsl", "resource", "target-host", "local-port", "divert-ip", "target-port"});
        auto [guest, io] = windows::redirect_stdio([&](HANDLE in, HANDLE out, HANDLE err) {
            return wsl::launch(options.required("wsl"), "/usr/lib/ssho/ssho-forward", in, out, err);
        }, 65536);
        auto stop = wil::scope_exit([&] {
            io = {};
            if (WaitForSingleObject(guest.get(), 2000) == WAIT_TIMEOUT)
                TerminateProcess(guest.get(), 1);
        });
        csio::io_context context{1};
        stdio_stream transport(io.read.get(), io.write.get());
        const auto status = run(context, run_tunnel_client(context, transport, config));
        DWORD code{};
        THROW_IF_WIN32_BOOL_FALSE(GetExitCodeProcess(guest.get(), &code));
        if (code != STILL_ACTIVE && code != 0)
            throw std::runtime_error("WSL worker exited with code " + std::to_string(code));
        return status;
    }
#endif
    return options.connect("ssho-forward", [&](auto &context, auto &channel, bool &announced) {
        config.announced = &announced;
        return run(context, run_tunnel_client(context, channel, config));
    });
}
} // namespace ssho
