#pragma once

#include "coroutines.hpp"

#include "yamux.hpp"
#include "yamux_io.hpp"

#include <boost/capy/error.hpp>
#include <boost/capy/concept/stream.hpp>
#include <boost/capy/ex/async_event.hpp>
#include <boost/capy/when_any.hpp>

#include <map>
#include <memory>
#include <span>
#include <system_error>
#include <utility>

namespace ssho::yamux {

template <capy::Stream Transport>
    requires requires(Transport &stream) { stream.cancel(); }
class multiplexer final {
public:
    class stream final {
        static task<results<std::size_t>> empty_transfer() { co_return {error_code{}, 0}; }

    public:
        stream(multiplexer &multiplexer, uint32_t id) : multiplexer_(multiplexer), id_(id) {}

        stream(stream &&other) noexcept
            : multiplexer_(other.multiplexer_), id_(std::exchange(other.id_, 0)) {}
        ~stream() {
            if (id_) {
                multiplexer_.session_.release(id_);
                multiplexer_.streams_.erase(id_);
            }
        }

        task<results<std::size_t>> read_some(capy::mutable_buffer buffer) {
            return multiplexer_.read(
                id_, {static_cast<octet *>(buffer.data()), buffer.size()});
        }

        template <capy::MutableBufferSequence BufferSequence>
        task<results<std::size_t>> read_some(const BufferSequence &buffers) {
            auto it = capy::buffer_sequence_begin(buffers);
            const auto end = capy::buffer_sequence_end(buffers);
            while (it != end && capy::mutable_buffer(*it).size() == 0)
                ++it;
            if (it == end)
                return empty_transfer();
            return read_some(capy::mutable_buffer(*it));
        }

        task<results<std::size_t>> write_some(capy::const_buffer buffer) {
            return multiplexer_.write(
                id_, {static_cast<const octet *>(buffer.data()), buffer.size()});
        }

        template <capy::ConstBufferSequence BufferSequence>
        task<results<std::size_t>> write_some(const BufferSequence &buffers) {
            auto it = capy::buffer_sequence_begin(buffers);
            const auto end = capy::buffer_sequence_end(buffers);
            while (it != end && capy::const_buffer(*it).size() == 0)
                ++it;
            if (it == end)
                return empty_transfer();
            return write_some(capy::const_buffer(*it));
        }

        task<results<>> write_datagram(bytes_view packet, deadline expires) {
            auto &mux = multiplexer_;
            auto &session = mux.session_;
            auto *events = mux.find_events(id_);
            while (events && !mux.stopped_ && !session.is_closed() && !session.is_local_closed(id_)) {
                events->writable.clear();
                if (std::chrono::steady_clock::now() >= expires)
                    co_return {error_code{}};
                if (session.write_datagram(id_, packet, expires)) {
                    mux.outbound_.set();
                    co_return {error_code{}};
                }
                // A lossy flow must keep draining its socket during credit starvation.
                if (expires != deadline::max())
                    co_return {error_code{}};
                auto [error] = co_await events->writable.wait();
                if (error)
                    co_return {error};
            }
            co_return {std::make_error_code(std::errc::broken_pipe)};
        }

        void close_write() {
            multiplexer_.close_write(id_);
        }
        void reset() {
            multiplexer_.reset(id_);
        }
        uint32_t id() const {
            return id_;
        }

    private:
        multiplexer &multiplexer_;
        uint32_t id_;
    };

    explicit multiplexer(Transport &transport, role role) : transport_(transport), session_(role) {}

    stream open_stream(bytes_view request = {}) {
        const uint32_t id = session_.open_stream(request);
        if (id != 0) {
            streams_.try_emplace(id, std::make_unique<stream_events>());
            outbound_.set();
        }
        return stream(*this, id);
    }

    task<results<stream>> accept_stream() {
        for (;;) {
            if (stopped_)
                co_return {failure_ ? failure_
                                    : std::make_error_code(std::errc::connection_aborted),
                           stream(*this, 0)};
            uint32_t id = 0;
            if (session_.accept_stream(&id)) {
                streams_.try_emplace(id, std::make_unique<stream_events>());
                co_return {error_code{}, stream(*this, id)};
            }
            if (session_.is_closed())
                co_return {std::make_error_code(std::errc::connection_aborted), stream(*this, 0)};
            accepted_.clear();
            if (session_.accept_stream(&id)) {
                streams_.try_emplace(id, std::make_unique<stream_events>());
                co_return {error_code{}, stream(*this, id)};
            }
            auto [error] = co_await accepted_.wait();
            if (error)
                co_return {error, stream(*this, 0)};
        }
    }

    task<results<std::size_t>> read(uint32_t id, std::span<octet> output) {
        stream_events *events = find_events(id);
        if (events == nullptr)
            co_return {std::make_error_code(std::errc::bad_file_descriptor), 0};
        for (;;) {
            if (stopped_)
                co_return {
                    failure_ ? failure_ : std::make_error_code(std::errc::connection_aborted), 0};
            const size_t count = session_.read(id, output);
            if (count != 0) {
                outbound_.set();
                co_return {error_code{}, count};
            }
            if (session_.is_remote_closed(id))
                co_return {capy::error::eof, 0};
            if (session_.is_closed())
                co_return {std::make_error_code(std::errc::connection_aborted), 0};
            events->readable.clear();
            const size_t ready_count = session_.read(id, output);
            if (ready_count != 0) {
                outbound_.set();
                co_return {error_code{}, ready_count};
            }
            if (session_.is_remote_closed(id))
                co_return {capy::error::eof, 0};
            auto [error] = co_await events->readable.wait();
            if (error)
                co_return {error, 0};
        }
    }

    task<results<std::size_t>> write(uint32_t id, bytes_view input) {
        stream_events *events = find_events(id);
        if (events == nullptr)
            co_return {std::make_error_code(std::errc::bad_file_descriptor), 0};
        while (!input.empty()) {
            if (stopped_)
                co_return {
                    failure_ ? failure_ : std::make_error_code(std::errc::connection_aborted), 0};
            const size_t count = session_.write(id, input);
            if (count != 0) {
                outbound_.set();
                co_return {error_code{}, count};
            }
            if (session_.is_closed() || session_.is_local_closed(id))
                co_return {std::make_error_code(std::errc::broken_pipe), 0};
            events->writable.clear();
            if (session_.is_writable(id))
                continue;
            auto [error] = co_await events->writable.wait();
            if (error)
                co_return {error, 0};
        }
        co_return {error_code{}, 0};
    }

    void close_write(uint32_t id) {
        if (session_.close_write(id))
            outbound_.set();
    }

    void reset(uint32_t id) {
        session_.reset(id);
        if (auto *events = find_events(id)) {
            events->readable.set();
            events->writable.set();
        }
        outbound_.set();
    }

    void shutdown(error_code error = std::make_error_code(std::errc::operation_canceled)) {
        fail(error);
    }

    error_code failure() const {
        return failure_;
    }

    task<results<>> run() {
        auto outcome = co_await capy::when_any(read_frames(), write_frames());
        if (outcome.index() == 0 && !failure_)
            failure_ = std::get<0>(outcome);
        stop();
        co_return {error_code{}};
    }

private:
    struct stream_events {
        capy::async_event readable;
        capy::async_event writable;
    };

    stream_events *find_events(uint32_t id) {
        const auto it = streams_.find(id);
        return it == streams_.end() ? nullptr : it->second.get();
    }

    task<results<>> read_frames() {
        while (!stopped_) {
            auto [error, frame] = co_await read_frame(transport_);
            if (error) {
                fail(error);
                co_return {error};
            }
            const frame_header header = frame.header;
            if (!session_.receive(std::move(frame))) {
                const auto protocol_error = std::make_error_code(std::errc::protocol_error);
                fail(protocol_error);
                co_return {protocol_error};
            }
            if (header.type == frame_type::window_update && (header.flags & syn) != 0) {
                accepted_.set();
            } else if (header.stream_id != 0) {
                stream_events *events = find_events(header.stream_id);
                if (!events)
                    continue; // Not yet accepted, or already released.
                if (header.type == frame_type::data)
                    events->readable.set();
                if (header.type == frame_type::window_update || (header.flags & rst))
                    events->writable.set();
            }
            outbound_.set();
            if (session_.is_closed())
                co_return {error_code{}};
        }
        co_return {std::make_error_code(std::errc::operation_canceled)};
    }

    task<results<>> write_frames() {
        for (;;) {
            if (stopped_)
                co_return {std::make_error_code(std::errc::operation_canceled)};
            frame frame;
            if (!session_.pop_outbound(&frame)) {
                outbound_.clear();
                if (!session_.pop_outbound(&frame)) {
                    auto [error] = co_await outbound_.wait();
                    if (error)
                        co_return {error};
                    continue;
                }
            }
            if (frame.expires != deadline::max() &&
                session_.discard_expired(frame, std::chrono::steady_clock::now())) {
                if (auto *events = find_events(frame.header.stream_id))
                    events->writable.set();
                continue;
            }
            auto [error, size] = co_await write_frame(transport_, frame);
            (void)size;
            if (error) {
                fail(error);
                co_return {error};
            }
        }
    }

    void fail(error_code error) {
        if (!failure_)
            failure_ = error;
        stop();
        transport_.cancel();
    }

    void stop() {
        stopped_ = true;
        for (auto &[id, events] : streams_) {
            (void)id;
            events->readable.set();
            events->writable.set();
        }
        accepted_.set();
        outbound_.set();
    }

    Transport &transport_;
    session session_;
    std::map<uint32_t, std::unique_ptr<stream_events>> streams_;
    capy::async_event accepted_;
    capy::async_event outbound_;
    error_code failure_;
    bool stopped_ = false;
};

} // namespace ssho::yamux
