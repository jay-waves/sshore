#pragma once

#include "types.hpp"

namespace ssho::procfs {
expected<str> read_self(str_view name);
}
