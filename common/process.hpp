#pragma once

#include "types.hpp"

namespace ssho::process {

// Creation stamp for matching a live PID against a previously observed process.
result<str> live_identity(u32 pid);

} // namespace ssho::process
