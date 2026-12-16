#pragma once
#include <libssh2.h>
#include <libssh2_sftp.h>
#include <memory>
#include <mutex>
#include <string>
#include <vector>

namespace ssho {
using attrs = LIBSSH2_SFTP_ATTRIBUTES;
struct entry {
    std::string name;
    attrs info;
};

// One blocking session per mount. WinFsp can dispatch requests concurrently.
class sftp_mount {
    std::unique_ptr<LIBSSH2_SFTP, decltype(&libssh2_sftp_shutdown)> sftp;
    std::string root;
    std::mutex lock;
    std::string cached;
    LIBSSH2_SFTP_HANDLE *owner = nullptr;
    uint64_t start = 0;
    int error() const;

  public:
    sftp_mount(LIBSSH2_SESSION *, std::string);
    int stat(const std::string &, attrs &);
    int list(const std::string &, std::vector<entry> &);
    int open(const std::string &, LIBSSH2_SFTP_HANDLE *&);
    int read(LIBSSH2_SFTP_HANDLE *, uint64_t, char *, size_t);
    void close(LIBSSH2_SFTP_HANDLE *);
};
int serve_mount(sftp_mount &, std::string);
} // namespace ssho
