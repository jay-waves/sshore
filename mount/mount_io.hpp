#pragma once
#include "coroutines.hpp"
#include <cstdint>
#include <stop_token>
#include <boost/capy/buffers.hpp>
#include <boost/corosio/io/io_stream.hpp>

namespace ssho {
bool stream_stopped();
int stdin_available();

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
