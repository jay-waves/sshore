#pragma once

#include "coroutines.hpp"
#include "ssh_fwd.hpp"
#include <memory>
#include <boost/capy/buffers.hpp>
#include <boost/corosio/tcp_socket.hpp>

struct ssh_channel_struct;

namespace ssho {
class ssh_channel_stream final {
public:
    ssh_channel_stream(csio::tcp_socket &, ssh_session, const str &command);
    int finish(int status);
    void cancel() noexcept { socket_.cancel(); }

    template<class Buffers> task<results<std::size_t>> read_some(const Buffers &buffers) {
        return read(first<capy::mutable_buffer>(buffers));
    }

    template<class Buffers> task<results<std::size_t>> write_some(const Buffers &buffers) {
        return write(first<capy::const_buffer>(buffers));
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

    task<results<std::size_t>> read(capy::mutable_buffer);
    task<results<std::size_t>> write(capy::const_buffer);
    task<results<>> wait(bool reader);

    csio::tcp_socket &socket_;
    std::unique_ptr<ssh_channel_struct, void (*)(ssh_channel_struct *)> channel_;
};
} // namespace ssho
