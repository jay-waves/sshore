#pragma once

#include "coroutines.hpp"
#include <boost/capy/buffers.hpp>
#include <boost/capy/cond.hpp>
#include <boost/capy/error.hpp>
#include <boost/capy/ex/async_event.hpp>
#include <boost/capy/concept/stream.hpp>
#include <boost/capy/buffers/buffer_copy.hpp>
#include <boost/corosio/tcp_socket.hpp>
#include <concepts>
#include <coroutine>
#include <span>

struct WOLFSSH;

namespace ssho {
using ssh_session = WOLFSSH *;
bool configure_ssh_session(ssh_session, csio::tcp_socket &);

inline constexpr u32 ssh_packet_size = 32 * 1024;

class ssh_channel_stream final {
public:
    ssh_channel_stream(csio::tcp_socket &socket, ssh_session ssh);
    ~ssh_channel_stream();
    ssh_channel_stream(const ssh_channel_stream &) = delete;
    ssh_channel_stream &operator=(const ssh_channel_stream &) = delete;
    auto remote_endpoint() const { return socket_.remote_endpoint(); }
    int available();
    int finish(int status);
    void cancel() noexcept;

    template<capy::MutableBufferSequence Buffers> auto read_some(const Buffers &buffers) {
        return operation<true>{*this, first<capy::mutable_buffer>(buffers)};
    }

    template<capy::ConstBufferSequence Buffers> auto write_some(const Buffers &buffers) {
        if constexpr (std::same_as<Buffers, capy::const_buffer>)
            return operation<false>{*this, buffers};
        const auto head = first<capy::const_buffer>(buffers);
        // Pack only the partial packet with the header. Leave whole packets
        // in the caller's buffer, including aligned bulk writes.
        const auto partial = (capy::buffer_size(buffers) - head.size()) % ssh_packet_size;
        if (partial && head.size() + partial <= ssh_packet_size) {
            auto n = capy::buffer_copy(capy::mutable_buffer(packet_.data(), head.size() + partial), buffers);
            return operation<false>{*this, {packet_.data(), n}};
        }
        return operation<false>{*this, head};
    }

private:
    template<class Buffer, class Buffers> static Buffer first(const Buffers &buffers) {
        if constexpr (std::same_as<Buffers, Buffer>) return buffers;
        auto it = capy::buffer_sequence_begin(buffers);
        const auto end = capy::buffer_sequence_end(buffers);
        for (; it != end; ++it)
            if (Buffer buffer(*it); buffer.size())
                return buffer;
        return {};
    }

    enum class need { done, input, output };
    using result = results<usize>;
    template<bool Read> struct operation {
        ssh_channel_stream &stream;
        std::conditional_t<Read, capy::mutable_buffer, capy::const_buffer> buffer;
        usize count{};
        error_code ec{};
        opt<task<void>> suspended{};

        bool await_ready() const noexcept { return !buffer.size(); }
        std::coroutine_handle<> await_suspend(std::coroutine_handle<> next,
                                               const capy::await_context *env) {
            if (env->stop_token.stop_requested() || stream.cancelled_) {
                ec = capy::error::canceled;
                return next;
            }
            if (stream.failure_) {
                ec = stream.failure_;
                return next;
            }
            // Only the path that actually needs I/O allocates a coroutine frame.
            auto state = step();
            if (state == need::done) return next;
            return suspended.emplace(resume(state)).await_suspend(next, env);
        }
        result await_resume() {
            if (suspended) suspended->await_resume();
            // Capy reports a full transfer as success, including a stop
            // racing with the flush of an already accepted packet.
            if (ec && count == buffer.size()) {
                if (ec != capy::cond::canceled) stream.failure_ = ec;
                ec.clear();
            }
            return {ec, count};
        }
        need step();
        task<void> resume(need);
    };

    struct readiness {
        bool active{};
        capy::async_event changed;
    };
    readiness input_, output_;
    bool cancelled_{};
    error_code failure_;
    int (*receive_)(ssh_session, void *, u32, void *);
    void *original_input_;
    arr<octet, ssh_packet_size> ciphertext_;
    std::span<const octet> received_;

    csio::tcp_socket &socket_;
    ssh_session channel_;
    arr<octet, ssh_packet_size> packet_; // One outstanding write per channel.
};
static_assert(capy::Stream<ssh_channel_stream>);
} // namespace ssho
