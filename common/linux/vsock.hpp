#pragma once

#include "types.hpp"

#include "unique_fd.hpp"

namespace ssho::vsock {
expected<unique_fd> accept_host();
} // namespace ssho::vsock
