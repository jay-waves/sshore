#pragma once

#include "coroutines.hpp"
#include <boost/corosio/tcp_socket.hpp>
#include <libssh/sftp.h>
#include <array>
#include <atomic>
#include <chrono>
#include <memory>
#include <mutex>
#include <optional>
#include <span>
#include <string>
#include <unordered_map>
#include <vector>

namespace ssho {
struct attrs {
    uint64_t filesize;
    uint32_t mtime;
    bool directory;
};
struct entry {
    std::string name;
    attrs info;
};

// Caller owns the session exclusively until the batch has drained.
struct read_result {
    int count;
    bool eof;
};
task<read_result> read_window(csio::tcp_socket &, sftp_file, uint64_t, std::span<char>);

class sftp_mount {
    csio::io_context &context;
    csio::tcp_socket &socket;
    std::unique_ptr<sftp_session_struct, decltype(&sftp_free)> sftp;
    std::string root;
    std::mutex lock;
    std::atomic_uint foreground{};
    std::unique_lock<std::mutex> acquire(bool bulk = false);
    using clock = std::chrono::steady_clock;
    struct metadata {
        std::optional<attrs> info;
        clock::time_point expires;
    };
    std::unordered_map<std::string, metadata> cache;
    void remember(const std::string &, std::optional<attrs>);
    std::string cached;
    sftp_file owner{};
    uint64_t start{};
    int error() const;


  public:
    sftp_mount(csio::io_context &, csio::tcp_socket &, ssh_session, std::string);
    int stat(const std::string &, attrs &);
    int list(const std::string &, std::vector<entry> &);
    int open(const std::string &, sftp_file &);
    int read(sftp_file, uint64_t, char *, size_t);
    void close(sftp_file);
};
int serve_mount(sftp_mount &, std::string);
} // namespace ssho
