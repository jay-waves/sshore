#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "tunnel_main.hpp"
#include "tunnel_server.hpp"
#ifndef _WIN32
#include "vsock.hpp"
#include <boost/corosio/posix_stream_descriptor.hpp>
#endif

namespace ssho {
cxxopts::Options tunnel_options_for_role() {
    cxxopts::Options options("ssho-forward", "Forward incoming streams to a destination");
#ifndef _WIN32
    options.add_options()("vsock", "Accept one connection from the WSL launcher");
#endif
    return options;
}

int serve_tunnel(const tunnel_options &options) {
#ifndef _WIN32
    if (options.args.count("vsock")) {
        options.only({"vsock"});
        csio::io_context context{1};
        auto socket = vsock::accept_host();
        if (!socket) throw std::system_error(socket.error(), "accept WSL VSOCK");
        csio::posix_stream_descriptor transport(context);
        if (auto ec = transport.assign(socket->value)) throw std::system_error(ec);
        socket->release();
        tunnel_setup setup;
        return run(context, run_tunnel_server(context, transport, setup, nullptr));
    }
#endif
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
