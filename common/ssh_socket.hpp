#pragma once

#include <wolfssh/ssh.h>

namespace ssho {
bool set_nonblocking(WS_SOCKET_T socket) noexcept;
} // namespace ssho
