#pragma once

#include "coroutines.hpp"

#include <boost/capy/results.hpp>
#include <boost/capy/task.hpp>
#include <boost/corosio/io_context.hpp>

#include <cstdint>
#include <string>

namespace ssho {

struct tunnel_target {
    str host;
    uint16_t port;
    uint8_t protocols;
};

template<class Transport>
task<results<>> run_tunnel_server(csio::io_context &, Transport &, tunnel_target);

} // namespace ssho
