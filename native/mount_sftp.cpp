#include "mount_sftp.hpp"
#include <algorithm>
#include <cerrno>
#include <cstring>
#include <stdexcept>
#ifdef SSHO_SNAPPY
#include <snappy.h>
#endif

namespace ssho {
sftp_mount::sftp_mount(LIBSSH2_SESSION *session, std::string path)
    : sftp(libssh2_sftp_init(session), libssh2_sftp_shutdown), root(std::move(path)) {
    if (!sftp)
        throw std::runtime_error("Cannot start SSH SFTP subsystem");
    while (!root.empty() && root.back() == '/')
        root.pop_back();
    attrs info{};
    if (stat("/", info) || !LIBSSH2_SFTP_S_ISDIR(info.permissions))
        throw std::runtime_error("Cannot access SFTP root directory");
}

int sftp_mount::error() const {
    switch (libssh2_sftp_last_error(sftp.get())) {
    case LIBSSH2_FX_NO_SUCH_FILE: return -ENOENT;
    case LIBSSH2_FX_PERMISSION_DENIED: return -EACCES;
    default: return -EIO;
    }
}

int sftp_mount::stat(const std::string &path, attrs &info) {
    std::lock_guard guard(lock);
    auto name = root + path;
    if (libssh2_sftp_lstat(sftp.get(), name.c_str(), &info))
        return error();
    return LIBSSH2_SFTP_S_ISDIR(info.permissions) || LIBSSH2_SFTP_S_ISREG(info.permissions)
               ? 0 : -ENOENT;
}

int sftp_mount::list(const std::string &path, std::vector<entry> &items) {
    std::lock_guard guard(lock);
    auto name = root + path;
    std::unique_ptr<LIBSSH2_SFTP_HANDLE, decltype(&libssh2_sftp_close_handle)> dir(
        libssh2_sftp_opendir(sftp.get(), name.c_str()), libssh2_sftp_close_handle);
    if (!dir)
        return error();
    for (;;) {
        char buf[4096];
        attrs info{};
        int n = libssh2_sftp_readdir(dir.get(), buf, sizeof buf, &info);
        if (n <= 0)
            return n ? error() : 0;
        std::string child(buf, n);
        if (child == "." || child == ".." || child.find('/') != std::string::npos ||
            child.find('\0') != std::string::npos)
            continue;
        if (LIBSSH2_SFTP_S_ISDIR(info.permissions) || LIBSSH2_SFTP_S_ISREG(info.permissions))
            items.push_back({std::move(child), info});
    }
}

int sftp_mount::open(const std::string &path, LIBSSH2_SFTP_HANDLE *&handle) {
    std::lock_guard guard(lock);
    auto name = root + path;
    handle = libssh2_sftp_open(sftp.get(), name.c_str(), LIBSSH2_FXF_READ, 0);
    return handle ? 0 : error();
}

int sftp_mount::read(LIBSSH2_SFTP_HANDLE *handle, uint64_t offset, char *out, size_t size) {
    std::lock_guard guard(lock);
#ifdef SSHO_SNAPPY
    // A single bounded window for repeated small reads. Never alter the SFTP wire format.
    if (owner == handle && offset >= start) {
        std::string data;
        auto delta = offset - start;
        if (snappy::Uncompress(cached.data(), cached.size(), &data) && delta <= data.size() &&
            size <= data.size() - delta) {
            std::memcpy(out, data.data() + delta, size);
            return static_cast<int>(size);
        }
    }
#endif
    libssh2_sftp_seek64(handle, offset);
    int done = 0;
    while (size) {
        auto n = libssh2_sftp_read(handle, out + done, size);
        if (n < 0)
            return done ? done : -EIO;
        if (!n)
            break;
        done += static_cast<int>(n);
        size -= n;
    }
#ifdef SSHO_SNAPPY
    if (done >= 4096 && done <= 131072) {
        snappy::Compress(out, done, &cached);
        owner = handle;
        start = offset;
    }
#endif
    return done;
}

void sftp_mount::close(LIBSSH2_SFTP_HANDLE *handle) {
    std::lock_guard guard(lock);
    if (owner == handle)
        owner = nullptr;
    libssh2_sftp_close_handle(handle);
}
} // namespace ssho
