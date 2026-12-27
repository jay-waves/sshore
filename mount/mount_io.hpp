#pragma once
#include <cstdint>
#include <thread>
#include <libssh/libssh.h>

namespace ssho {
std::jthread start_mount_stream(std::uintptr_t stop_pipe);
// Read up to the requested size. Capy assembles fragmented frames.
int read_mount_stream(void *, std::uint32_t);
int write_mount_stream(const void *, std::uint32_t, const void *, std::uint32_t);
bool mount_stream_failed();
bool mount_stopped();
bool stream_stopped(std::uintptr_t stop_pipe);
int stdin_available();
void wait_mount_channel(socket_t fd);
} // namespace ssho
