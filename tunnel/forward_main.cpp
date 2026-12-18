#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "tunnel_main.hpp"
#include "tunnel_server.hpp"

namespace ssho {
cxxopts::Options tunnel_options_for_role() {
    cxxopts::Options options("ssho-forward", "Forward incoming streams to a destination");
    options.add_options()("ready", "Write a readiness byte before Yamux");
    return options;
}

int serve_tunnel(const tunnel_options &options) {
    const auto &args = options.args;
    tunnel_target destination{options.target(), 0, options.mask};
    if (args.count("stdio")) {
        options.only({"stdio", "ready", "target-host", "target-port"});
        if (args.count("target-port"))
            destination.port = options.port("target-port");
        csio::io_context context{1};
        stdio_stream transport;
        if (args.count("ready") && !(std::cout << "R" << std::flush))
            return 1;
        return run(context, run_tunnel_server(context, transport, std::move(destination)));
    }
    if (args.count("ready") || args.count("target-port"))
        throw std::invalid_argument("Readiness byte and port override require stdio");
    const bool allocate = args.count("resource");
    if (!allocate)
        options.virtual_ip();
    // Only the resource key crosses SSH. Keep the destination on this machine.
    auto command = options.worker("/usr/lib/ssho/ssho-capture") + " --stdio --protocol " + options.protocol;
    command += allocate ? " --resource " + options.resource() : " --virtual-ip " + options.required("virtual-ip");
    u32 assigned = 0;
    return options.connect(command, [&](auto &context, auto &channel, bool &announced) {
        return run(context, after_peer_ready(channel, allocate, [&](u32 slot) -> task<results<>> {
            if (assigned && slot != assigned)
                co_return {std::make_error_code(std::errc::address_in_use)};
            if (slot && !assigned) {
                assigned = slot;
                command += " --virtual-ip " + tunnel_ip(slot);
            }
            const auto ready = slot ? "READY " + tunnel_ip(slot) + "\n" : "READY\n";
            if (!announced && !(std::cout << ready << std::flush))
                co_return {std::make_error_code(std::errc::broken_pipe)};
            announced = true;
            co_return co_await run_tunnel_server(context, channel, destination);
        }));
    });
}
} // namespace ssho
