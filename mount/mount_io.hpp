#pragma once
#include <cstdint>
#include <libssh/libssh.h>

namespace ssho {
bool mount_stopped();
bool stream_stopped(std::uintptr_t stop_pipe);
int stdin_available();
void wait_mount_channel(socket_t fd);
} // namespace ssho
