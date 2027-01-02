#pragma once

#include "types.hpp"

namespace ssho {
// Object identity survives rename and aliases. Version is a change hint,
// never a replacement for lease and watch invalidation.
struct qid {
    u8 type{};
    u32 version{};
    u64 path{};
    bool operator==(const qid &) const = default;
};

struct read_range {
    u64 offset{};
    u32 count{};
};

struct file_metadata {
    u64 size;
    u32 mode, atime, mtime;
    qid id{};
};

enum class lock_type : u8 { shared, exclusive, unlock };

struct attribute_update {
    opt<u64> size;
    opt<u32> mode, atime, mtime;
    opt<bool> read_only;
    bool shrink_only{};
};

namespace fio {
enum class creation { open_existing, only_if_not_exist, if_needed };

using access_mask = u32;
namespace access {
// Data access combines read/write with an optional append modifier.
inline constexpr access_mask read = 1, write = 2, append = 4, data = read | write | append;
inline constexpr access_mask inspect = 1 << 3, inspect_link = 1 << 4, enumerate = 1 << 5,
    watch = 1 << 6, attributes = 1 << 7, resize = 1 << 8, remove = 1 << 9,
    remove_dir = 1 << 10, rename = 1 << 11;
} // namespace access
} // namespace fio
} // namespace ssho
