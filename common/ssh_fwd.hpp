#pragma once

struct WOLFSSH;
namespace ssho {
using ssh_session = WOLFSSH *;
bool wait_ssh(ssh_session, bool write, int timeout);
}
