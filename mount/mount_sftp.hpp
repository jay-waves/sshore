#pragma once

#include "coroutines.hpp"
#include "mount_cache.hpp"
#include "mount_scheduler.hpp"
#include <boost/corosio/tcp_socket.hpp>
#include <libssh/sftp.h>
#include <memory>
#include <future>
#include <type_traits>

#ifdef _WIN32
#include "mount_mirror_windows.hpp"
#endif

namespace ssho {
namespace detail {
template<auto Release>
struct ssh_deleter {
    void operator()(auto *p) const noexcept { Release(p); }
};

template<class Pointer, auto Release>
using ssh_ptr = std::unique_ptr<std::remove_pointer_t<Pointer>, ssh_deleter<Release>>;
} // namespace detail

struct attribute_update {
    std::optional<u64> size;
    std::optional<u32> mode, atime, mtime;
    std::optional<bool> read_only;
};

class sftp_mount {
    csio::io_context &context;
    csio::tcp_socket &socket;
    detail::ssh_ptr<sftp_session, sftp_free> sftp;
    str root, home;
    bool windows_paths{};
    const bool writable;
    session_queue queue;
    metadata_cache cache;
    struct list_result {
        int status;
        std::shared_ptr<const listing> items;
    };
    ankerl::unordered_dense::map<str, std::shared_future<list_result>> pending_lists;
    int read_directory(const str &, listing &, session_queue::lease &);
    sftp_statvfs_struct volume{};
    std::chrono::steady_clock::time_point volume_expires{};
    read_cache<sftp_file> reads;
    struct {
        u64 stat_hits{}, list_hits{}, read_hits{}, read_bytes{}, write_bytes{}, batches{};
    } stats;
    int error() const;

  public:
    const auto &metrics() const { return stats; }
#ifdef _WIN32
    volume_mirror mirror{"/", false, false};
#endif
    sftp_mount(csio::io_context &, csio::tcp_socket &, ssh_session, str, bool, bool managed, bool windows);
    str remote_root() const { return root.empty() ? "/" : root; }
    const str &remote_home() const { return home; }
    bool uses_windows_paths() const { return windows_paths; }
    bool read_write() const { return writable; }
    int stat(const str &, attrs &);
    int readlink(const char *, char *, size_t);
    int list(const str &, listing &);
    int open(const str &, sftp_file &, int flags = 0, unsigned mode = 0);
    int space(sftp_statvfs_struct &);
    int fstat(sftp_file, attrs &);
    int write(sftp_file, u64, const char *, size_t);
    int sync(sftp_file);
    int mkdir(const char *, unsigned);
    int remove(const char *, bool directory);
    int rename(const char *, const char *, bool replace);
    int setattr(const char *, sftp_file, attribute_update);
    int truncate(const char *, u64, sftp_file = nullptr);
    int read(sftp_file, u64, char *, size_t);
    void close(sftp_file);
};
int serve_mount(sftp_mount &, str);
} // namespace ssho
