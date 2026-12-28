#pragma once

#include "coroutines.hpp"
#include "ssh_fwd.hpp"
#include <boost/capy/buffers.hpp>
#include <boost/corosio/tcp_socket.hpp>

namespace ssho {
class ssh_channel_stream final {
public:
    ssh_channel_stream(csio::tcp_socket &socket, ssh_session ssh) : socket_(socket), channel_(ssh) {}
    ssh_channel_stream(const ssh_channel_stream &) = delete;
    ssh_channel_stream &operator=(const ssh_channel_stream &) = delete;
    auto remote_endpoint() const { return socket_.remote_endpoint(); }
    int available();
    int finish(int status);
    void cancel() noexcept { socket_.cancel(); }

    template<class Buffers> task<results<std::size_t>> read_some(const Buffers &buffers) {
        return transfer(first<capy::mutable_buffer>(buffers));
    }

    template<class Buffers> task<results<std::size_t>> write_some(const Buffers &buffers) {
        return transfer(first<capy::const_buffer>(buffers));
    }

private:
    template<class Buffer, class Buffers> static Buffer first(const Buffers &buffers) {
        auto it = capy::buffer_sequence_begin(buffers);
        const auto end = capy::buffer_sequence_end(buffers);
        for (; it != end; ++it)
            if (Buffer buffer(*it); buffer.size())
                return buffer;
        return {};
    }

    template<class Buffer> task<results<std::size_t>> transfer(Buffer);
    task<results<>> wait(bool reader);

    csio::tcp_socket &socket_;
    ssh_session channel_;
};
} // namespace ssho
