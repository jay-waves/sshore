#include <winsock2.h>
#include <windows.h>
#include <io.h>
#include "mount_io.hpp"
#include <cerrno>
#include <cstdio>
#include <ios>

namespace ssho {
bool mount_stopped() {
    DWORD available{};
    return !PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE), nullptr, 0, nullptr, &available, nullptr)
           || available != 0;
}

bool stream_stopped(std::uintptr_t stop_pipe) {
    return (stop_pipe && !PeekNamedPipe(reinterpret_cast<HANDLE>(stop_pipe), nullptr, 0, nullptr, nullptr, nullptr))
        || !PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE), nullptr, 0, nullptr, nullptr, nullptr);
}

int stdin_available() {
    DWORD bytes{};
    if (!PeekNamedPipe(reinterpret_cast<HANDLE>(_get_osfhandle(_fileno(stdin))),
                       nullptr, 0, nullptr, &bytes, nullptr))
        return -1;
    return bytes != 0;
}

void wait_mount_channel(socket_t fd) {
    WSAPOLLFD input{fd, POLLRDNORM, 0};
    if (WSAPoll(&input, 1, 50) == SOCKET_ERROR)
        throw std::ios_base::failure("Cannot poll mount channel");
}
} // namespace ssho
