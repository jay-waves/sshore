#pragma once

#include "file_types.hpp"

namespace ssho {
struct filesystem_space {
    u64 f_bsize, f_frsize, f_blocks, f_bfree, f_bavail;
    u64 f_files, f_ffree, f_favail, f_namemax;
};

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
