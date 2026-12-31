#pragma once
#include "coroutines.hpp"
#include "tunnel_setup.hpp"

namespace ssho {
template<class Transport>
int run_tunnel_server(csio::io_context &, Transport &, tunnel_setup &, bool *announced);
}
