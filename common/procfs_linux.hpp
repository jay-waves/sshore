#pragma once

#include "types.hpp"

namespace ssho::procfs {
result<str> read_self(str_view name);
}
