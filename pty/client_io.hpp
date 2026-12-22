#pragma once

#include "types.hpp"

namespace pty {
ssho::error_code write_stdout(ssho::str_view data);
ssho::error_code read_stdin(char *data, ssho::usize cap, ssho::usize &count, bool &eof);
} // namespace pty
