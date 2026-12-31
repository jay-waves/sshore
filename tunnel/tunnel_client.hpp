#pragma once

#include "coroutines.hpp"
#include "tunnel_setup.hpp"

namespace ssho {

struct tunnel_client_config {
    tunnel_setup setup;
    bool *announced = nullptr;
};

template <class Transport>
int run_tunnel_client(csio::io_context &context, Transport &transport, tunnel_client_config config);

} // namespace ssho
