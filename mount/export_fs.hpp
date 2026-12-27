#pragma once

#include "types.hpp"
#include <llfio/llfio.hpp>
#include <filesystem>

namespace ssho {
namespace fs = std::filesystem;
}

namespace ssho::export_fs {
namespace io = LLFIO_V2_NAMESPACE;
using path = fs::path;
using base = io::path_handle;
using file = io::file_handle;
using directory = io::directory_handle;
using native = io::native_handle_type;
using bits = native::disposition;
using creation = file::creation;

#ifdef _WIN32
path root_path(const path &);
#else
inline const path &root_path(const path &p) { return p; }
#endif

enum class access { inspect, inspect_link, enumerate, watch, read, write, attributes, resize, remove, remove_dir, rename };

// Keep the OS-specific resolution policy at the point of open. The returned
// LLFIO handle owns the object used by subsequent metadata and data operations.
native open_child(const base &, const path &, access, creation, bool writable_on_create = true);

inline directory open_dir(const base &root, const path &name, creation create = creation::open_existing) {
    return directory(open_child(root, name, access::enumerate, create), directory::flag::none);
}

inline file open_file(const base &root, const path &name, access mode,
                      creation create = creation::open_existing, bool writable_on_create = true) {
    file f(open_child(root, name, mode, create, writable_on_create), file::flag::none);
    if (mode == access::read || mode == access::write || mode == access::resize) {
        if (io::stat_t(f, io::stat_t::want::type).st_type != fs::file_type::regular)
            throw std::system_error(std::make_error_code(std::errc::operation_not_supported));
    }
    return f;
}

inline usize read_at(file &f, u64 offset, io::byte *data, usize length) {
    auto result = f.read(offset, {{data, length}});
#ifdef _WIN32
    // LLFIO reports STATUS_END_OF_FILE for a read starting at or beyond EOF.
    if (!result && result.error() == io::ntkernel_error(static_cast<NTSTATUS>(0xC0000011)))
        return 0;
#endif
    return result.value();
}

inline auto parent(const base &root, const path &name) {
    return open_dir(root, name.has_parent_path() ? name.parent_path() : ".");
}

void mkdir(const base &, const path &);
void remove(const base &, const path &, bool is_dir);
void rename(const base &, const path &from, const path &to, bool replace);
bool match_sha256(const base &, const path &, str_view expected);
} // namespace ssho::export_fs
