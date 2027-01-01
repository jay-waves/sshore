#include "export_fs.hpp"
#include <fcntl.h>
#include <sys/stat.h>
#include <unistd.h>

namespace ssho::export_fs {
void mkdir(const fio::dir &root, const path &name) {
    auto dir = parent(root, name);
    if (mkdirat(dir.get(), name.filename().c_str(), 0700))
        throw std::system_error(errno, std::generic_category());
}

void remove(const fio::dir &root, const path &name, bool is_dir) {
    auto dir = parent(root, name);
    if (unlinkat(dir.get(), name.filename().c_str(), is_dir ? AT_REMOVEDIR : 0))
        throw std::system_error(errno, std::generic_category());
}

void rename(const fio::dir &root, const path &from, const path &to, bool replace) {
    auto dest = parent(root, to);
    auto src = parent(root, from);
    if (renameat2(src.get(), from.filename().c_str(), dest.get(),
                  to.filename().c_str(), replace ? 0 : RENAME_NOREPLACE))
        throw std::system_error(errno, std::generic_category());
}
} // namespace ssho::export_fs
