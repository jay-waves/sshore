#pragma once

#include "types.hpp"

namespace ssho::process {

// Creation stamp for matching a live PID against a previously observed process.
result<str> live_identity(u32 pid);

#if defined(__linux__) || defined(__APPLE__)
result<str> working_directory(u32 pid);
result<str> process_name(u32 pid);
#endif

} // namespace ssho::process
