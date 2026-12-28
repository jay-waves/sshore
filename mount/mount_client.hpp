#pragma once

#include "coroutines.hpp"
#include "mount_cache.hpp"
#include "mount_scheduler.hpp"
#include <boost/corosio/tcp_socket.hpp>
#include "ssh_fwd.hpp"
#include <cstdint>
#include <memory>
#include <expected>
#include <functional>
#include <iosfwd>
#include <optional>
#include <span>
#include <stop_token>

namespace ssho {
namespace rpc { class request; struct response; }
using file_id = u64;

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

class mount_client {
    csio::io_context &context;
    csio::tcp_socket *socket;
    struct connection;
    box<connection> wire;
    using callback = std::function<void(u32, rpc::response &)>;
    int exchange(std::span<rpc::request>, const callback &);
    int call(rpc::request, const callback & = {});
    int call(opt<rpc::request>, rpc::request, const callback &);
    void changed(str_view);
    str root{"/"}, home{"/"}, hostname;
    bool windows_paths{};
    bool writable;
    bool report_stats{};
    session_queue queue;
    vec<rpc::request> transfers;
    str encoded_write;
    metadata_cache cache;
    struct subscriptions;
    box<subscriptions> watches;
    hash_map<file_id, str> handle_dirs;
    u64 generation{};
    bool poll_events();
    opt<rpc::request> watch(str_view);
    void watched(bool ok);
    void invalidate(str_view, bool include_parent = true);
    using list_result = std::expected<directory_snapshot, int>;
    int read_directory(const str &, listing *, std::stop_token, opt<rpc::request>);
    list_result load_list(const str &, std::stop_token);
    filesystem_space volume{};
    steady_clock::time_point volume_expires{};
    read_cache<file_id> reads;
    struct {
        u64 watch_acks{}, watch_errors{}, changes{}, resets{};
        u64 stat_hits{}, list_hits{}, read_hits{}, read_bytes{}, write_bytes{}, batches{}, write_batches{};
    } stats;
    struct transfer_result {
        int count;
        bool eof;
    };
    template<class Byte>
    transfer_result transfer_window(file_id, u64 offset, std::span<Byte>);
    void read_identity(bool measure, str_view identity);
    void initialize(bool measure, const str &request);
    struct directory_prefetch;
    box<directory_prefetch> prefetch;

  public:
    ~mount_client();
    const auto &metrics() const { return stats; }
    mount_client(csio::io_context &, csio::tcp_socket &, ssh_session, const str &, bool writable, bool measure = false);
    mount_client(csio::io_context &, bool measure, int (*read_stream)(void *, u32));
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
    enum class intent { data, metadata };
    int open(const str &, file_id &, int flags = 0, unsigned mode = 0, intent = intent::data);
    result<bool, int> match_sha256(const str &, const arr<u8, 32> &);
    int space(filesystem_space &);
    int fstat(file_id, attrs &);
    int write(file_id, u64, const char *, size_t);
    int sync(file_id);
    int mkdir(const char *, unsigned);
    int remove(const char *, bool directory);
    int rename(const char *, const char *, bool replace);
    int setattr(const char *, file_id, attribute_update, attrs *updated = nullptr);
    int truncate(const char *, u64, file_id = 0);
    int read(file_id, u64, char *, size_t);
    void close(file_id);
};
struct mount_lifetime {
    bool &ready;
    bool managed;
    str hostname, destination;
    bool disconnected{}, stream{};
    std::uintptr_t stop_pipe{};
    str visit_history{};
    bool mirror{};
    void announce(mount_client &);
    void wait(mount_client &, std::stop_token = {});
};
int mount_main(int argc, char **argv);
int serve_mount(mount_client &, str, mount_lifetime &);
} // namespace ssho
