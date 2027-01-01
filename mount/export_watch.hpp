#pragma once

#include "coroutines.hpp"
#include "export_fs.hpp"
#include <functional>
#include <stop_token>

namespace ssho::export_fs {
// The native watch is armed before acknowledgement. A reset means names
// may have disappeared or the platform dropped events.
struct directory_watch {
    virtual ~directory_watch() = default;
    virtual task<bool> next() = 0;
};

using watch_factory = std::function<box<directory_watch>(fio::dir)>;
watch_factory monitor(csio::io_context &, std::stop_token);
} // namespace ssho::export_fs
