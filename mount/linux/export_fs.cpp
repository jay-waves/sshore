#include "export_fs.hpp"
#include <fcntl.h>
#include <linux/openat2.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <sys/uio.h>
#include <unistd.h>

namespace ssho::fio {
namespace {
[[noreturn]] void fail() { throw std::system_error(errno, std::generic_category()); }
}

dir dir::open(const fs::path &path) {
    int fd = ::open(path.c_str(), O_PATH | O_DIRECTORY | O_CLOEXEC);
    if (fd < 0) fail();
    return dir(owner(fd));
}

fs::path dir::current_path() const {
    return fs::read_symlink("/proc/self/fd/" + std::to_string(get()));
}

metadata handle::stat() const {
    struct statx st{};
    if (statx(get(), "", AT_EMPTY_PATH, STATX_MODE | STATX_TYPE | STATX_SIZE |
              STATX_ATIME | STATX_MTIME, &st)) fail();
    if (!S_ISREG(st.stx_mode) && !S_ISDIR(st.stx_mode) && !S_ISLNK(st.stx_mode))
        throw std::system_error(std::make_error_code(std::errc::operation_not_supported));
    return {st.stx_size, st.stx_mode & (S_IFMT | 0777u),
            u32(st.stx_atime.tv_sec), u32(st.stx_mtime.tv_sec)};
}

result<usize> file::read(u64 offset, std::span<char> buffer) const noexcept {
    if (offset > INT64_MAX) return unexpected_error(std::errc::invalid_argument);
    ssize_t n;
    do {
        n = pread(get(), buffer.data(), buffer.size(), off_t(offset));
    } while (n < 0 && errno == EINTR);
    if (n < 0) return std::unexpected(error_code(errno, std::generic_category()));
    return usize(n);
}

void file::write(u64 offset, str_view data, bool append) const {
    if (!append && (offset > INT64_MAX || data.size() > INT64_MAX - offset))
        throw std::system_error(std::make_error_code(std::errc::invalid_argument));
    while (!data.empty()) {
        iovec buf{const_cast<char *>(data.data()), data.size()};
        auto n = append ? pwritev2(get(), &buf, 1, 0, RWF_APPEND)
                        : pwrite(get(), data.data(), data.size(), off_t(offset));
        if (n < 0 && errno == EINTR) continue;
        if (n < 0) fail();
        if (!n) throw std::system_error(std::make_error_code(std::errc::io_error));
        data.remove_prefix(n);
        offset += n;
    }
}

u64 file::size() const {
    struct statx st{};
    if (statx(get(), "", AT_EMPTY_PATH, STATX_SIZE, &st)) fail();
    return st.stx_size;
}

void file::resize(u64 length) const {
    if (ftruncate(get(), off_t(length))) fail();
}

void file::sync() const {
    if (fsync(get())) fail();
}

void file::close() {
    if (::close(resource.release())) fail();
}
} // namespace ssho::fio

namespace ssho::export_fs {
fio::owner open_child(const fio::dir &root, const path &name, access mode, creation create, bool) {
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
    int fd = static_cast<int>(syscall(SYS_openat2, root.get(), name.c_str(), &how, sizeof how));
    if (fd < 0)
        throw std::system_error(errno, std::generic_category());
    fio::owner result(fd);
    if (mode == access::read || mode == access::write || mode == access::resize) {
        struct statx st{};
        if (statx(fd, "", AT_EMPTY_PATH, STATX_TYPE, &st))
            throw std::system_error(errno, std::generic_category());
        if (!S_ISREG(st.stx_mode))
            throw std::system_error(std::make_error_code(std::errc::operation_not_supported));
    }
    return result;
}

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
