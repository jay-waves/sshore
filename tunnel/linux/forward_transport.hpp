#pragma once
#include "coroutines.hpp"

#include "tunnel_main.hpp"
#include <cxxopts.hpp>
#include "tunnel_server.hpp"
#include "linux/vsock.hpp"
#include <boost/corosio/posix_stream_descriptor.hpp>

namespace ssho {
inline void add_forward_options(cxxopts::Options &options) {
    options.add_options()("vsock", "Accept one connection from the WSL launcher");
}

inline opt<int> serve_forward_transport(const tunnel_options &options) {
    if (options.args.count("vsock")) {
        options.only({"vsock"});
        csio::io_context context{1};
        auto socket = vsock::accept_host();
        if (!socket) throw std::system_error(socket.error(), "accept WSL VSOCK");
        csio::posix_stream_descriptor transport(context);
        if (auto ec = transport.assign(socket->value)) throw std::system_error(ec);
        socket->release();
        tunnel_setup setup;
        return run_tunnel_server(context, transport, setup, nullptr);
    }
    return {};
}
} // namespace ssho
