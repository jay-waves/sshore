#pragma once

#include "../types.hpp"
#include <windows.h>
#include <wil/resource.h>

namespace ssho::wsl {

result<DWORD> launch_interactive(str_view distro, str_view command);

// The caller owns the redirected handles and decides when to stop the process.
result<wil::unique_handle> launch(str_view distro, str_view command, HANDLE input, HANDLE output, HANDLE error);

} // namespace ssho::wsl
