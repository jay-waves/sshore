#pragma once

#include "types.hpp"

#ifdef _WIN32
#include <winsock2.h>
#include <windows.h>
#include <wil/resource.h>
#else
#include "unique_fd.hpp"
#endif

namespace ssho::vsock {
#ifdef _WIN32
// The startup pipe is private to this launch and carries no application data.
expected<wil::unique_socket> connect_guest(HANDLE startup);
#else
expected<unique_fd> accept_host();
#endif
} // namespace ssho::vsock
