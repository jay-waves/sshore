#include "tunnel_main.hpp"
#include "ssh_channel_stream.hpp"
#include <cxxopts.hpp>
#include "stdio_stream.hpp"
#include "tunnel_client_impl.hpp"
#include "tunnel_pool.hpp"

namespace ssho {
cxxopts::Options tunnel_options_for_role() {
    return cxxopts::Options("ssho-capture", "Capture traffic for a tunnel");
}

int serve_tunnel(const tunnel_options &options) {
    tunnel_client_config config;
    if (options.peer) {
        csio::io_context context{1};
        stdio_stream transport(context);
        return run_tunnel_client(context, transport, config);
    }
    config.setup.profile = options.profile;
    config.setup.target = options.target();
    tunnel_pool pool;
    config.setup.slot = u16(pool.acquire(options.resource(), config.setup.mask()));
    return options.connect("ssho-forward", [&](auto &context, auto &channel, bool &announced) {
        config.announced = &announced;
        return run_tunnel_client(context, channel, config);
    });
}
} // namespace ssho
