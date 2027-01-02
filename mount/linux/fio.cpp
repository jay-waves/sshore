#include "fio.hpp"
#include <format>
#include <fcntl.h>
#include <linux/openat2.h>
#include <sys/stat.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <cstdio>
#include <sys/syscall.h>
#include <sys/uio.h>
#include <unistd.h>

namespace ssho::fio {
file_key file::identity() const noexcept {
    struct stat st{};
    if (fstat(get(), &st)) return {};
    return {st.st_dev, st.st_ino, 0};
}

read_claim::read_claim(file_key id, bool writing) : key(id) {
    if (key == file_key{}) return;
    sockaddr_un name{};
    name.sun_family = AF_UNIX;
    // Abstract UNIX names disappear with the last descriptor.
    std::snprintf(name.sun_path + 1, sizeof(name.sun_path) - 1, "ssho.%llu.%llu",
                  static_cast<unsigned long long>(key[0]), static_cast<unsigned long long>(key[1]));
    unique_fd fd(socket(AF_UNIX, SOCK_DGRAM | SOCK_CLOEXEC | SOCK_NONBLOCK, 0));
    if (fd.value < 0) return;
    auto *address = reinterpret_cast<sockaddr *>(&name);
    if (!bind(fd.value, address, sizeof(name)))
        marker = std::move(fd);
    else if (writing && errno == EADDRINUSE)
        sendto(fd.value, "!", 1, MSG_DONTWAIT, address, sizeof(name));
}

bool read_claim::available() const noexcept {
    if (marker.value < 0) return false;
    char signal;
    return recv(marker.value, &signal, 1, MSG_PEEK | MSG_DONTWAIT) < 0 && errno == EAGAIN;
}

namespace {
[[noreturn]] void fail() { throw std::system_error(errno, std::generic_category()); }
}

dir dir::open(const fs::path &path) {
    int fd = ::open(path.c_str(), O_PATH | O_DIRECTORY | O_CLOEXEC);
    if (fd < 0) fail();
    return dir(owner(fd));
}

fs::path dir::current_path() const {
    return fs::read_symlink(std::format("/proc/self/fd/{}", get()));
}

metadata fd::stat() const {
    struct stat st{};
    if (fstat(get(), &st)) fail();
    if (!S_ISREG(st.st_mode) && !S_ISDIR(st.st_mode) && !S_ISLNK(st.st_mode))
        throw std::system_error(errors::operation_not_supported);
    return {u64(st.st_size), st.st_mode & (S_IFMT | 0777u),
            u32(st.st_atim.tv_sec), u32(st.st_mtim.tv_sec),
            object_id(st.st_mode, st.st_dev, st.st_ino,
                      u64(st.st_mtim.tv_sec) * 1000000000 + st.st_mtim.tv_nsec)};
}

path_handle path_handle::clone() const {
    auto copy = fcntl(get(), F_DUPFD_CLOEXEC, 0);
    if (copy < 0) fail();
    return path_handle(owner(copy));
}

file reopen(const path_handle &node, access_mask mode) {
    auto type = node.stat().mode;
    if (S_ISDIR(type) && (mode & access::data))
        throw std::system_error(std::make_error_code(std::errc::is_a_directory));
    if (!S_ISREG(type)) throw std::system_error(errors::operation_not_supported);
    int flags = mode & access::write ? (mode & access::read ? O_RDWR : O_WRONLY) : O_RDONLY;
    if (mode == access::resize) flags = O_RDWR;
    auto path = std::format("/proc/self/fd/{}", node.get());
    auto fd = ::open(path.c_str(), flags | O_CLOEXEC | O_NONBLOCK | O_NOCTTY);
    if (fd < 0) fail();
    return file(owner(fd), mode);
}

bool file::try_lock(lock_type type, u64 start, u64 length) const {
    struct flock range{};
    range.l_type = type == lock_type::unlock ? F_UNLCK : type == lock_type::shared ? F_RDLCK : F_WRLCK;
    range.l_whence = SEEK_SET;
    range.l_start = off_t(start);
    range.l_len = off_t(length);
    if (!fcntl(get(), F_OFD_SETLK, &range)) return true;
    if (errno == EAGAIN || errno == EACCES) return false;
    fail();
}

expected<usize> file::read_at(u64 offset, std::span<char> buffer) const noexcept {
    if (offset > INT64_MAX) return unexpected_error(std::errc::invalid_argument);
    ssize_t n;
    do {
        n = pread(get(), buffer.data(), buffer.size(), off_t(offset));
    } while (n < 0 && errno == EINTR);
    if (n < 0) return std::unexpected(error_code(errno, std::generic_category()));
    return usize(n);
}

void file::write_at(u64 offset, str_view data) const {
    const bool append = can(access::append);
    if (!append && (offset > INT64_MAX || data.size() > INT64_MAX - offset))
        throw std::system_error(errors::invalid_argument);
    while (!data.empty()) {
        iovec buf{const_cast<char *>(data.data()), data.size()};
        auto n = append ? pwritev2(get(), &buf, 1, 0, RWF_APPEND)
                        : pwrite(get(), data.data(), data.size(), off_t(offset));
        if (n < 0 && errno == EINTR) continue;
        if (n < 0) fail();
        if (!n) throw std::system_error(errors::io_error);
        data.remove_prefix(n);
        offset += n;
    }
}

u64 file::size() const {
    struct statx st{};
    if (statx(get(), "", AT_EMPTY_PATH, STATX_SIZE, &st)) fail();
    return st.stx_size;
}

void file::set_size(u64 length) const {
    if (ftruncate(get(), off_t(length))) fail();
}

void file::apply(const attribute_update &change) const {
    if (change.size && (!change.shrink_only || *change.size < size()))
        set_size(*change.size);
    if (change.read_only) {
        struct stat current{};
        if (fstat(get(), &current)) fail();
        auto before = current.st_mode & 07777u;
        auto after = *change.read_only ? before & ~0222u : before | 0200u;
        if (!S_ISDIR(current.st_mode) && before != after && fchmod(get(), after)) fail();
    } else if (change.mode && fchmod(get(), *change.mode & 07777)) {
        fail();
    }
    if (change.atime || change.mtime) {
        auto time = [](opt<u32> t) -> timespec { return {t.value_or(0), t ? 0 : UTIME_OMIT}; };
        const timespec times[] = {time(change.atime), time(change.mtime)};
        if (futimens(get(), times)) fail();
    }
}

void file::flush() const {
    if (fsync(get())) fail();
}

void file::close() {
    if (::close(resource.release())) fail();
}

owner open_child(const path_handle &root, const std::filesystem::path &name, access_mask mode, creation create, bool) {
    open_how how{};
    how.resolve = RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS;
    how.flags = O_CLOEXEC | O_NONBLOCK | O_NOCTTY;
    if (mode == access::inspect_link)
        how.flags = O_CLOEXEC | O_PATH | O_NOFOLLOW;
    else if (mode == access::inspect)
        how.flags = O_CLOEXEC | O_PATH;
    else if (mode == access::enumerate)
        how.flags |= O_DIRECTORY;
    else if (mode & (access::write | access::resize))
        how.flags |= (mode & (access::read | access::resize)) ? O_RDWR : O_WRONLY;
    if (create == creation::only_if_not_exist || create == creation::if_needed) {
        how.flags |= O_CREAT;
        how.mode = 0600;
        if (create == creation::only_if_not_exist)
            how.flags |= O_EXCL;
    }
    // An independent enumeration cursor on a walked directory needs openat2(".").
    const char *child = mode == access::enumerate && name.empty() ? "." : name.c_str();
    int fd = static_cast<int>(syscall(SYS_openat2, root.get(), child, &how, sizeof how));
    if (fd < 0)
        throw std::system_error(errno, std::generic_category());
    owner result(fd);
    if (mode & (access::read | access::write | access::resize)) {
        struct statx st{};
        if (statx(fd, "", AT_EMPTY_PATH, STATX_TYPE, &st))
            throw std::system_error(errno, std::generic_category());
        if (S_ISDIR(st.stx_mode))
            throw std::system_error(std::make_error_code(std::errc::is_a_directory));
        if (!S_ISREG(st.stx_mode))
            throw std::system_error(errors::operation_not_supported);
    }
    return result;
}
} // namespace ssho::fio
