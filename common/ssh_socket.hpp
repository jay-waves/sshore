#pragma once

#include <wolfssh/ssh.h>

namespace ssho {
bool wait_ssh(WOLFSSH *, bool write, int timeout);
bool set_nonblocking(WS_SOCKET_T socket) noexcept;
} // namespace ssho
