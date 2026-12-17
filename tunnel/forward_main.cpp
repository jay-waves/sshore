#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "tunnel_main.hpp"
#include "tunnel_server.hpp"
#include <boost/capy/io/read.hpp>
#include <boost/corosio/timeout.hpp>
#include <chrono>

namespace ssho {
cxxopts::Options tunnel_options_for_role() {
    cxxopts::Options options("ssho-forward", "Forward incoming streams to a destination");
    options.add_options()("ready", "Write a readiness byte before Yamux");
    return options;
}

// The capture side opens Yamux streams regardless of who initiated SSH.
// Consume exactly one readiness byte so a coalesced first frame stays intact.
ssho::task<ssho::results<>> accept_capture(csio::io_context &context,
                                            ssho::ssh_channel_stream &transport,
                                            ssho::tunnel_target target, bool &announced) {
    char ready{};
    auto [error, count] = co_await csio::timeout(
        capy::read(transport, capy::mutable_buffer(&ready, 1)), std::chrono::seconds(30));
    if (error || count != 1 || ready != 'R')
        co_return {error ? error : std::make_error_code(std::errc::protocol_error)};
    if (!announced && !(std::cout << "READY\n" << std::flush))
        co_return {std::make_error_code(std::errc::broken_pipe)};
    announced = true;
    co_return co_await ssho::run_tunnel_server(context, transport, std::move(target));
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
        if (args.count("ready"))
            std::cout << "R" << std::flush;
        return run(context, run_tunnel_server(context, transport, std::move(destination)));
    }
    if (args.count("ready") || args.count("target-port"))
        throw std::invalid_argument("Readiness byte and port override require stdio");
    options.virtual_ip();
    // The target remains on this machine.
    auto command = options.worker("/usr/lib/ssho/ssho-capture") + " --stdio --virtual-ip " +
                   options.required("virtual-ip") + " --protocol " + options.protocol;
    return options.connect(command, [&](auto &context, auto &channel, bool &announced) {
        return run(context, accept_capture(context, channel, destination, announced));
    });
}
} // namespace ssho
