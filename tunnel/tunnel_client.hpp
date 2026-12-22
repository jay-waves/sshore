#pragma once

#include "coroutines.hpp"
#include "tunnel_setup.hpp"

namespace ssho {

struct tunnel_client_config {
    bool daemon_flows = false;
    u16 listener_port = 0;
    u16 target_port = 0;
    u32 divert_ip = 0;
    arr<u8, 4> virtual_ip{};
    tunnel_setup setup;
    bool *announced = nullptr;
};

template <class Transport>
task<results<>> run_tunnel_client(csio::io_context &context, Transport &transport,
                                  tunnel_client_config config);

} // namespace ssho
