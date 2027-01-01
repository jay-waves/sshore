#pragma once

#include "types.hpp"

namespace ssho {
struct attrs {
    u64 filesize;
    u32 mtime;
    bool directory;
    u32 atime{}, permissions{};
    bool symlink{};
};

struct entry {
    str name;
    attrs info;
};

using listing = vec<entry>;
using directory_snapshot = arc<const listing>;
} // namespace ssho
