#pragma once
#include "coroutines.hpp"
#include <cstdint>
#include <stop_token>
#include <boost/capy/buffers.hpp>
#ifdef _WIN32
#include <boost/capy/ex/immediate.hpp>
#else
#include <boost/corosio/posix_stream_descriptor.hpp>
#endif

namespace ssho {
#ifdef _WIN32
void start_mount_stream(std::uintptr_t stop_pipe);
// Read up to the requested size. Capy assembles fragmented frames.
int read_mount_stream(void *, std::uint32_t);
int write_mount_stream(const void *, std::uint32_t, const void *, std::uint32_t);
bool mount_stream_failed();
// Wait for a scope command or stream hangup, without consuming RPC data.
bool wait_mount_activity(bool scopes, std::uintptr_t stop_pipe, std::stop_token stop, int timeout_ms);
#endif
bool stream_stopped();
int stdin_available();

class mount_pipes {
    bool scopes_;
#ifdef _WIN32
    std::uintptr_t stop_pipe_;
#else
    csio::io_context &context_;
    csio::posix_stream_descriptor input_, output_, lease_;
    std::stop_source shutdown_;
    str commands_;
    bool closed_{};
    task<void> watch_lease();
    task<bool> activity(int timeout_ms);
#endif

public:
    mount_pipes(csio::io_context &, bool scopes, std::uintptr_t stop_pipe);
#ifdef _WIN32
    bool closed() const { return mount_stream_failed(); }
    capy::immediate<results<usize>> read_some(capy::mutable_buffer);
    capy::immediate<results<usize>> write_some(capy::const_buffer);
#else
    bool closed() const { return closed_; }
    auto read_some(capy::mutable_buffer buffer) { return input_.read_some(buffer); }
    auto write_some(capy::const_buffer buffer) { return output_.write_some(buffer); }
#endif
    bool wait(std::stop_token, int timeout_ms);
    bool scope_line(str &line);
    void cancel();
    void shutdown();
};
} // namespace ssho
