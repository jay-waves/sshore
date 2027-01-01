#pragma once

#include "mount_types.hpp"
#include <map>
#include <stop_token>

namespace ssho {
class ssh_channel_stream;
class mount_loop;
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
    struct state;
    box<state> impl;
    void initialize(const str &request);

public:
    using list_result = expected<directory_snapshot, int>;
    ~mount_client();
    mount_client(mount_loop &, ssh_channel_stream &, const str &, bool writable, str_view scope);
    explicit mount_client(mount_loop &);
    const str &remote_root() const;
    const str &remote_hostname() const;
    const str &remote_home() const;
    bool uses_windows_paths() const;
    bool connected();
    opt<str> change_scope(str_view key, str_view path);
    bool mounted(const str &point);
    bool read_write() const;
    expected<entry, int> resolve(const str &);
    int stat(const str &, attrs &);
    int readlink(const char *, char *, size_t);
    list_result list(const str &);
    void start_prefetch();
    void stop_prefetch();
    u64 metadata_epoch();
    int check_empty(const str &);
    enum class intent { data, metadata };
    int open(const str &, file_id &, int flags = 0, unsigned mode = 0, intent = intent::data);
    expected<bool, int> match_sha256(const str &, const arr<u8, 32> &);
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
    mount_loop &loop;
    bool &ready;
    str hostname, destination;
    bool disconnected{};
    std::map<str, str> *scopes{};
    void announce(mount_client &);
    void wait(mount_client &, std::stop_token = {});
};
int mount_main(int argc, char **argv);
int serve_mount(mount_client &, mount_lifetime &);
} // namespace ssho
