#include "export_fs.hpp"
#include <fcntl.h>
#include <linux/openat2.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <unistd.h>

namespace ssho::export_fs {
native open_child(const base &root, const path &name, access mode, creation create, bool) {
    open_how how{};
    how.resolve = RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS;
    how.flags = O_CLOEXEC | O_NONBLOCK | O_NOCTTY;
    if (mode == access::inspect_link)
        how.flags = O_CLOEXEC | O_PATH | O_NOFOLLOW;
    else if (mode == access::inspect)
        how.flags = O_CLOEXEC | O_PATH;
    else if (mode == access::enumerate)
        how.flags |= O_DIRECTORY;
    else if (mode == access::write || mode == access::resize)
        how.flags |= O_RDWR;
    if (create == creation::only_if_not_exist || create == creation::if_needed) {
        how.flags |= O_CREAT;
        how.mode = 0600;
        if (create == creation::only_if_not_exist)
            how.flags |= O_EXCL;
    }
    int fd = static_cast<int>(syscall(SYS_openat2, root.native_handle().fd, name.c_str(), &how, sizeof how));
    if (fd < 0)
        throw std::system_error(errno, std::generic_category());
    auto kind = bits::kernel_handle | bits::readable;
    if (mode == access::write || mode == access::resize)
        kind |= bits::writable;
    return native(kind | (mode == access::enumerate ? bits::directory : bits::file | bits::seekable), fd);
}

void mkdir(const base &root, const path &name) {
    auto dir = parent(root, name);
    if (mkdirat(dir.native_handle().fd, name.filename().c_str(), 0700))
        throw std::system_error(errno, std::generic_category());
}

void remove(const base &root, const path &name, bool is_dir) {
    auto dir = parent(root, name);
    if (unlinkat(dir.native_handle().fd, name.filename().c_str(), is_dir ? AT_REMOVEDIR : 0))
        throw std::system_error(errno, std::generic_category());
}

void rename(const base &root, const path &from, const path &to, bool replace) {
    auto dest = parent(root, to);
    auto src = parent(root, from);
    if (renameat2(src.native_handle().fd, from.filename().c_str(), dest.native_handle().fd,
                  to.filename().c_str(), replace ? 0 : RENAME_NOREPLACE))
        throw std::system_error(errno, std::generic_category());
}
} // namespace ssho::export_fs
