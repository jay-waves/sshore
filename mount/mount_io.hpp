#pragma once
#include "coroutines.hpp"
#include <cstdint>
#include <stop_token>
#include <boost/capy/buffers.hpp>
#ifdef _WIN32
#include <boost/corosio/win_stream_handle.hpp>
#include <condition_variable>
#include <mutex>
#else
#include <boost/corosio/posix_stream_descriptor.hpp>
#endif

namespace ssho {
bool stream_stopped();
int stdin_available();

class mount_pipes {
    bool scopes_;
    bool closed_{};
    std::stop_source shutdown_;
    task<void> watch_lease();
#ifdef _WIN32
    using descriptor = csio::win_stream_handle;
    std::mutex mutex_;
    std::condition_variable_any changed_;
#else
    csio::io_context &context_;
    using descriptor = csio::posix_stream_descriptor;
    str commands_;
    task<bool> activity(int timeout_ms);
#endif
    descriptor input_, output_, lease_;

public:
    mount_pipes(csio::io_context &, bool scopes, std::uintptr_t stop_pipe);
    bool closed() const { return closed_; }
    auto read_some(capy::mutable_buffer buffer) { return input_.read_some(buffer); }
    auto write_some(const auto &buffers) { return output_.write_some(buffers); }
    bool wait(std::stop_token, int timeout_ms);
    bool scope_line(str &line);
    void cancel();
    void shutdown() { shutdown_.request_stop(); }
};
} // namespace ssho
