#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "tunnel_main.hpp"
#include "tunnel_client.hpp"
#include "byte_order.hpp"
#include "tunnel_pool.hpp"

namespace ssho {
cxxopts::Options tunnel_options_for_role() {
    cxxopts::Options options("ssho-capture", "Capture traffic for a tunnel");
    options.add_options()("target-port", "Destination TCP port", cxxopts::value<str>())
                         ("local-port", "Loopback TCP port", cxxopts::value<str>());
    return options;
}

int serve_tunnel(const tunnel_options &options) {
    const auto &args = options.args;
    tunnel_client_config config;
    if (options.peer) {
        csio::io_context context{1};
        stdio_stream transport;
        return run(context, run_tunnel_client(context, transport, config));
    }
    config.setup.profile = options.profile;
    config.setup.target = options.target();
    tunnel_pool pool;
    u32 slot = 0;
    if (args.count("resource")) {
        const u32 pinned = args.count("virtual-ip") ? options.virtual_ip() & 0xffff : 0;
        slot = pool.acquire(options.resource(), config.setup.mask(), pinned);
    }
    if (slot || args.count("virtual-ip")) {
        const auto ip = slot ? 0x7f090000u | slot : options.virtual_ip();
        config.virtual_ip = {127, 9, u8(ip >> 8), u8(ip)};
    }
    config.listener_port = options.port("local-port", true);
    config.setup.slot = u16(slot);
    if (args.count("target-port"))
        config.target_port = options.port("target-port");
    return options.connect("ssho-forward", [&](auto &context, auto &channel, bool &announced) {
        config.announced = &announced;
        return run(context, run_tunnel_client(context, channel, config));
    });
}
} // namespace ssho
