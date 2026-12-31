#pragma once
#include "coroutines.hpp"
#include <cstdint>
#include <stop_token>
#ifndef _WIN32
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
    task<int> read(void *, u32);
    task<int> write(const void *, u32);
    bool wait(std::stop_token, int timeout_ms);
    bool scope_line(str &line);
    void cancel();
    void shutdown();
};
} // namespace ssho
