#pragma once
#include <cstdint>
#include <stop_token>

namespace ssho {
void start_mount_stream(std::uintptr_t stop_pipe);
// Read up to the requested size. Capy assembles fragmented frames.
int read_mount_stream(void *, std::uint32_t);
int write_mount_stream(const void *, std::uint32_t, const void *, std::uint32_t);
bool mount_stream_failed();
// Wait for a scope command or stream hangup, without consuming RPC data.
bool wait_mount_activity(bool scopes, std::uintptr_t stop_pipe, std::stop_token stop, int timeout_ms);
bool stream_stopped(std::uintptr_t stop_pipe);
int stdin_available();
} // namespace ssho
