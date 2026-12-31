#pragma once
#include "mount_io.hpp"

namespace ssho {
inline task<int> read_pipe(mount_pipes &pipes, void *data, u32 size) {
    if (pipes.closed()) co_return -1;
    auto [ec, n] = co_await pipes.read_some({data, size});
    co_return ec ? -1 : static_cast<int>(n);
}
} // namespace ssho
