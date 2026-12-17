#pragma once

#include "coroutines.hpp"
#include "mount_cache.hpp"
#include <boost/corosio/tcp_socket.hpp>
#include <libssh/sftp.h>
#include <array>
#include <atomic>
#include <chrono>
#include <memory>
#include <mutex>
#include <span>
#include <string>
#include <vector>

#ifdef _WIN32
#include "mount_mirror_windows.hpp"
#endif

namespace ssho {
struct entry {
    std::string name;
    attrs info;
};

// Caller owns the session exclusively until the batch has drained.
struct read_result {
    int count;
    bool eof;
};

class sftp_mount {
    csio::io_context &context;
    csio::tcp_socket &socket;
    std::unique_ptr<sftp_session_struct, decltype(&sftp_free)> sftp;
    std::string root;
    const bool writable;
    std::mutex lock;
    std::atomic_uint foreground{};
    std::unique_lock<std::mutex> acquire(bool bulk = false);
    metadata_cache cache;
    size_t cached_size{};
    std::string cached;
    sftp_file owner{};
    uint64_t start{};
    int error() const;

  public:
#ifdef _WIN32
    volume_mirror mirror{"/", false, false};
#endif
    sftp_mount(csio::io_context &, csio::tcp_socket &, ssh_session, std::string, bool = false);
    bool read_write() const { return writable; }
    int stat(const std::string &, attrs &);
    int list(const std::string &, std::vector<entry> &);
    int open(const std::string &, sftp_file &, int flags = 0, unsigned mode = 0);
    int space(sftp_statvfs_struct &);
    int fstat(sftp_file, attrs &);
    int write(sftp_file, uint64_t, const char *, size_t);
    int sync(sftp_file);
    int mkdir(const char *, unsigned);
    int remove(const char *, bool directory);
    int rename(const char *, const char *, bool replace);
    int truncate(const char *, uint64_t);
    int read(sftp_file, uint64_t, char *, size_t);
    void close(sftp_file);
};
int serve_mount(sftp_mount &, std::string);
} // namespace ssho
