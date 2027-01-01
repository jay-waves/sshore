#pragma once
#include "tunnel_setup.hpp"

namespace boost::corosio { class io_context; }

namespace ssho {
template<class Transport>
int run_tunnel_server(boost::corosio::io_context &, Transport &, tunnel_setup &, bool *announced);
}
