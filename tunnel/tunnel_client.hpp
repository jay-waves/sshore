#pragma once

#include "tunnel_setup.hpp"

namespace boost::corosio { class io_context; }

namespace ssho {

struct tunnel_client_config {
    tunnel_setup setup;
    bool *announced = nullptr;
};

template <class Transport>
int run_tunnel_client(boost::corosio::io_context &context, Transport &transport, tunnel_client_config config);

} // namespace ssho
