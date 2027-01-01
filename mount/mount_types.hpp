#pragma once

#include "file_types.hpp"

namespace ssho {
struct attrs {
    u64 filesize;
    u32 mtime;
    bool directory;
    u32 atime{}, permissions{};
    bool symlink{};
    qid id{};
};

struct entry {
    str name;
    attrs info;
};

using listing = vec<entry>;
using directory_snapshot = arc<const listing>;
} // namespace ssho
