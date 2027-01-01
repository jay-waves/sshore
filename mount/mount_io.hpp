#pragma once
#include "coroutines.hpp"
#include <cstdint>
#include <stop_token>
#include <boost/capy/buffers.hpp>
#include <boost/corosio/io/io_stream.hpp>

namespace ssho {
bool stream_stopped();

// Small headers share a read. Large payloads bypass the lookahead buffer.
template<class Source, usize Size>
struct buffered_input {
    Source &source;
    arr<char, Size> bytes{};
    str_view pending{};

    task<results<usize>> read_some(const auto &buffers) {
        capy::mutable_buffer dest(*capy::buffer_sequence_begin(buffers));
        if (!dest.size()) co_return {error_code{}, 0};
        if (pending.empty()) {
            if (dest.size() >= Size) co_return co_await source.read_some(dest);
            auto [ec, n] = co_await source.read_some(capy::mutable_buffer(bytes.data(), Size));
            if (ec) co_return {ec, 0};
            if (!n) co_return {errors::io_error, 0};
            pending = {bytes.data(), n};
        }
        auto n = pending.copy(static_cast<char *>(dest.data()), dest.size());
        pending.remove_prefix(n);
        co_return {error_code{}, n};
    }
};

class mount_pipes {
    bool scopes_;
    bool closed_{};
    std::stop_source shutdown_;
    task<void> watch_lease();
    struct impl;
    box<impl> state_;
    csio::io_stream &input() noexcept;
    csio::io_stream &output() noexcept;

public:
    mount_pipes(csio::io_context &, bool scopes, std::uintptr_t stop_pipe);
    ~mount_pipes();
    bool closed() const { return closed_; }
    auto read_some(capy::mutable_buffer buffer) { return input().read_some(buffer); }
    auto write_some(const auto &buffers) { return output().write_some(buffers); }
    bool wait(std::stop_token, int timeout_ms);
    bool scope_line(str &line);
    void cancel();
    void shutdown() { shutdown_.request_stop(); }
};
} // namespace ssho
