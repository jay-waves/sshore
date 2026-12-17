#pragma once

#include <boost/corosio/io_context.hpp>
#include <boost/corosio/tcp_socket.hpp>

#include <array>
#include <cstdint>
#include <string>

#include "coroutines.hpp"

namespace ssho {

class ssh_channel_stream;

struct tunnel_client_config {
    u16 listener_port = 0;
    u16 target_port = 0;
    u32 divert_ip = 0;
    std::string cgroup_path;
    std::array<u8, 4> virtual_ip{};
    u8 protocol_mask = 3;
    std::string ready;
    bool *announced = nullptr;
    bool low_latency = false;
};

template <class Transport>
task<results<>> run_tunnel_client(csio::io_context &context, Transport &transport,
                                  tunnel_client_config config);

} // namespace ssho
