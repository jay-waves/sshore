#include "export_fs.hpp"
#include <fcntl.h>
#include <sys/stat.h>
#include <unistd.h>

namespace ssho::export_fs {
fio::metadata mkdir(const fio::path_handle &root, const path &name, u32 mode) {
    auto dir = parent(root, name);
    if (mkdirat(dir.get(), name.filename().c_str(), mode & 0700))
        throw std::system_error(errno, std::generic_category());
    return dir.walk(name.filename()).stat();
}

void remove(const fio::path_handle &root, const path &name, bool is_dir) {
    auto dir = parent(root, name);
    if (unlinkat(dir.get(), name.filename().c_str(), is_dir ? AT_REMOVEDIR : 0))
        throw std::system_error(errno, std::generic_category());
}

void rename(const fio::path_handle &root, const path &from, const fio::path_handle &target, const path &to, bool replace) {
    auto dest = parent(target, to);
    auto src = parent(root, from);
    if (renameat2(src.get(), from.filename().c_str(), dest.get(),
                  to.filename().c_str(), replace ? 0 : RENAME_NOREPLACE))
        throw std::system_error(errno, std::generic_category());
}
} // namespace ssho::export_fs
