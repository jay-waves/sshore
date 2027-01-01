#pragma once

#include "file_types.hpp"
#include "mount_types.hpp"
#include <map>
#include <stop_token>

namespace ssho {
class ssh_channel_stream;
class mount_loop;

struct filesystem_space {
    u64 f_bsize, f_frsize, f_blocks, f_bfree, f_bavail;
    u64 f_files, f_ffree, f_favail, f_namemax;
};

class mount_client {
    struct state;
    box<state> impl;
    void initialize(str_view name, str_view key);

public:
    // The session outlives its files. Explicit close reports CLUNK errors.
    class file {
        friend class mount_client;
        state *impl{};
        u64 handle{};

    public:
        file() = default;
        file(file &&) noexcept;
        ~file();
        explicit operator bool() const { return handle != 0; }
        int stat(attrs &);
        int setattr(attribute_update, attrs *updated = nullptr);
        int read(u64, char *, size_t);
        int write(u64, const char *, size_t);
        int sync();
        int try_lock(lock_type, u64 start = 0, u64 length = 0);
        int close();
    };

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
    int readlink(const char *, char *, size_t);
    list_result list(const str &);
    void start_prefetch();
    void stop_prefetch();
    u64 metadata_epoch();
    int check_empty(const str &);
    int walk(str_view, file &);
    int open(str_view, file &, int flags = 0, unsigned mode = 0, attrs *opened = nullptr);
    expected<bool, int> match_sha256(const str &, const arr<u8, 32> &);
    int space(filesystem_space &);
    int mkdir(const char *, unsigned);
    int remove(const char *, bool directory);
    int rename(const char *, const char *, bool replace);
    int setattr(str_view, attribute_update, attrs *updated = nullptr);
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
