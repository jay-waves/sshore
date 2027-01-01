#pragma once

#include "types.hpp"

namespace ssho {
struct attribute_update {
    opt<u64> size;
    opt<u32> mode, atime, mtime;
    opt<bool> read_only;
    bool shrink_only{};
};

namespace fio {
enum class creation { open_existing, only_if_not_exist, if_needed };

enum class access {
    inspect, inspect_link, enumerate, watch, read, write, append, attributes, resize,
    remove, remove_dir, rename
};

constexpr bool writable(access mode) noexcept {
    return mode == access::write || mode == access::append || mode == access::resize;
}
} // namespace fio
} // namespace ssho
