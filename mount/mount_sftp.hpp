#pragma once

#include "coroutines.hpp"
#include "mount_cache.hpp"
#include "mount_scheduler.hpp"
#include <boost/corosio/tcp_socket.hpp>
#include "ssh_fwd.hpp"
#include <cstdint>
#include <memory>
#include <expected>
#include <future>
#include <iosfwd>
#include <optional>
#include <span>
#include <stop_token>

struct sftp_file_struct;
struct sftp_session_struct;

namespace ssho {
using sftp_file = ::sftp_file_struct *;

struct filesystem_space {
    u64 f_bsize, f_frsize, f_blocks, f_bfree, f_bavail;
    u64 f_files, f_ffree, f_favail, f_namemax;
};

struct attribute_update {
    opt<u64> size;
    opt<u32> mode, atime, mtime;
    opt<bool> read_only;
    bool shrink_only{};
};

class sftp_mount {
    csio::io_context &context;
    csio::tcp_socket *socket;
    box<sftp_session_struct, void (*)(sftp_session_struct *)> sftp;
    str root{"/"}, home{"/"}, hostname;
    bool windows_paths{};
    bool writable;
    bool report_stats{};
    usize read_block{}, write_block{};
    session_queue queue;
    str encoded_write;
    metadata_cache cache;
    struct subscriptions;
    box<subscriptions> watches;
    hash_map<sftp_file, str> handle_dirs;
    u64 generation{};
    void offer_events();
    bool poll_events();
    void watch(const str &, bool directory);
    void invalidate(str_view, bool include_parent = true);
    using list_result = std::expected<directory_snapshot, int>;
    struct pending_list {
        u64 generation;
        std::shared_future<list_result> future;
    };
    ankerl::unordered_dense::map<str, pending_list> pending_lists;
    int read_directory(const str &, listing *, session_queue::lease &, std::stop_token = {});
    list_result load_list(const str &, std::stop_token);
    filesystem_space volume{};
    steady_clock::time_point volume_expires{};
    read_cache<sftp_file> reads;
    struct {
        u64 watch_acks{}, watch_errors{}, changes{}, resets{};
        u64 stat_hits{}, list_hits{}, read_hits{}, read_bytes{}, write_bytes{}, batches{}, write_batches{};
    } stats;
    struct transfer_result {
        int count;
        bool eof;
    };
    template<class Byte>
    task<transfer_result> transfer_window(sftp_file, u64 offset, std::span<Byte>);
    transfer_result run_batch(task<transfer_result>);
    int error() const;
    void read_identity(bool measure);
    void initialize(bool measure, const str &request);
    struct directory_prefetch;
    box<directory_prefetch> prefetch;

  public:
    ~sftp_mount();
    const auto &metrics() const { return stats; }
    sftp_mount(csio::io_context &, csio::tcp_socket &, ssh_session, const str &, bool writable, bool measure = false);
    sftp_mount(csio::io_context &, ssh_session, bool measure, int (*read_stream)(void *, u32));
    void report(std::ostream &) const;
    const str &remote_root() const { return root; }
    const str &remote_hostname() const { return hostname; }
    const str &remote_home() const { return home; }
    bool uses_windows_paths() const { return windows_paths; }
    bool connected();
    bool mounted(const str &point);
    bool measuring() const { return report_stats; }
    bool read_write() const { return writable; }
    result<entry, int> resolve(const str &);
    int stat(const str &, attrs &);
    int readlink(const char *, char *, size_t);
    list_result list(const str &);
    void start_prefetch(const str &history);
    void stop_prefetch();
    u64 metadata_epoch();
    int check_empty(const str &);
    int open(const str &, sftp_file &, int flags = 0, unsigned mode = 0);
    result<bool, int> match_sha256(const str &, const arr<u8, 32> &);
    int space(filesystem_space &);
    int fstat(sftp_file, attrs &);
    int write(sftp_file, u64, const char *, size_t);
    int sync(sftp_file);
    int mkdir(const char *, unsigned);
    int remove(const char *, bool directory);
    int rename(const char *, const char *, bool replace);
    int setattr(const char *, sftp_file, attribute_update, attrs *updated = nullptr);
    int truncate(const char *, u64, sftp_file = nullptr);
    int read(sftp_file, u64, char *, size_t);
    void close(sftp_file);
};
struct mount_lifetime {
    bool &ready;
    bool managed;
    str hostname, destination;
    bool disconnected{}, stream{};
    std::uintptr_t stop_pipe{};
    str visit_history{};
    bool mirror{};
    void announce(sftp_mount &);
    void wait(sftp_mount &, std::stop_token = {});
};
int mount_main(int argc, char **argv);
int serve_mount(sftp_mount &, str, mount_lifetime &);
} // namespace ssho
