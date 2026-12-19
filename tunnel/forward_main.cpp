#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "tunnel_main.hpp"
#include "tunnel_server.hpp"

namespace ssho {
cxxopts::Options tunnel_options_for_role() {
    return cxxopts::Options("ssho-forward", "Forward incoming streams to a destination");
}

int serve_tunnel(const tunnel_options &options) {
    if (options.peer) {
        csio::io_context context{1};
        stdio_stream transport;
        tunnel_setup setup;
        return run(context, run_tunnel_server(context, transport, setup, nullptr));
    }
    tunnel_setup setup{options.profile, options.target()};
    if (options.args.count("resource"))
        setup.resource = options.resource();
    if (options.args.count("virtual-ip") || setup.resource.empty())
        setup.slot = u16(options.virtual_ip());
    return options.connect("ssho-capture", [&](auto &context, auto &channel, bool &announced) {
        return run(context, run_tunnel_server(context, channel, setup, &announced));
    });
}
} // namespace ssho
