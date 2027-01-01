#pragma once

#include "file_types.hpp"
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

class mount_client {
    struct state;
    box<state> impl;
    void initialize(str_view name, str_view key);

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
    opt<str> attach(str_view key, str_view path);
    bool detach(str_view key);
    bool mounted(const str &point);
    bool read_write() const;
    expected<entry, int> resolve(const str &);
    int stat(str_view, attrs &);
    int fstat(file_id, attrs &);
    int readlink(const char *, char *, size_t);
    list_result list(const str &);
    void start_prefetch();
    void stop_prefetch();
    u64 metadata_epoch();
    int check_empty(const str &);
    int walk(file_id base, str_view, file_id &);
    int openat(file_id base, str_view, file_id &, int flags = 0, unsigned mode = 0,
               attrs *opened = nullptr);
    int open(str_view path, file_id &file, int flags = 0, unsigned mode = 0, attrs *opened = nullptr) {
        return openat(0, path, file, flags, mode, opened);
    }
    expected<bool, int> match_sha256(const str &, const arr<u8, 32> &);
    int space(filesystem_space &);
    int write(file_id, u64, const char *, size_t);
    int sync(file_id);
    int try_lock(file_id, lock_type, u64 start = 0, u64 length = 0);
    int mkdir(const char *, unsigned);
    int remove(const char *, bool directory);
    int rename(const char *, const char *, bool replace);
    int setattr(str_view, attribute_update, attrs *updated = nullptr);
    int fsetattr(file_id, attribute_update, attrs *updated = nullptr);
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
