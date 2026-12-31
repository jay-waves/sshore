#pragma once

#include "types.hpp"

#include <winsock2.h>
#include <windows.h>
#include <wil/resource.h>

namespace ssho::vsock {
// The startup pipe is private to this launch and carries no application data.
expected<wil::unique_socket> connect_guest(HANDLE startup);
} // namespace ssho::vsock
