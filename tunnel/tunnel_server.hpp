#pragma once

#include "coroutines.hpp"

#include <boost/capy/results.hpp>
#include <boost/capy/task.hpp>
#include <boost/corosio/io_context.hpp>

#include <cstdint>
#include <string>

namespace ssho {

task<results<>> run_tunnel_server(csio::io_context &context, str target_host, uint16_t target_port);

} // namespace ssho
