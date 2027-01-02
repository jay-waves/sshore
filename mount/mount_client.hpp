#pragma once

#include "file_types.hpp"
#include "mount_types.hpp"
#include <map>
#include <stop_token>
#include <utility>

namespace ssho {
class ssh_channel_stream;
class mount_loop;

class mount_client {
    struct state;
    box<state> impl;
    void initialize(str_view name, str_view key);

public:
    using list_result = expected<directory_snapshot, int>;

    // The session outlives its files. Explicit close reports CLUNK errors.
    class file {
        friend class mount_client;
        friend struct state;
        state *impl{};
        u64 handle{}, scope{};
        qid identity{};
        attrs snapshot{};
        u64 snapshot_epoch{};
        steady_clock::time_point expires{};
        void remember(const attrs &, u64 epoch);
        str watch_path;
        auto key() const { return std::pair{scope, identity.path}; }

    public:
        file() = default;
        file(file &&) noexcept;
        ~file();
        explicit operator bool() const { return handle != 0; }
        qid id() const { return identity; }
        bool same_object(const file &) const;
        int stat(attrs &, bool fresh = false);
        list_result list();
        int check_empty();
        int setattr(attribute_update, attrs *updated = nullptr);
        int read(u64, char *, size_t);
        int write(u64, const char *, size_t, attrs *updated = nullptr);
        int sync();
        int try_lock(lock_type, u64 start = 0, u64 length = 0);
        int close();
    };

    // Borrowed for one namespace operation. A relative name never goes
    // through the attachment prefix router.
    struct name {
        const file *dir{};
        str_view path;
        name(str_view path) : path(path) {}
        name(const str &path) : path(path) {}
        name(const char *path) : path(path) {}
        name(const file &dir, str_view path) : dir(&dir), path(path) {}
    };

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
    list_result opendir(const str &, file &);
    void start_prefetch();
    void stop_prefetch();
    u64 metadata_epoch();
    int check_empty(const str &);
    int walk(name, file &, attrs *walked = nullptr);
    int open(name, file &, int flags = 0, unsigned mode = 0, attrs *opened = nullptr,
             read_range first = {0, 16 * 1024});
    expected<bool, int> match_sha256(const str &, const arr<u8, 32> &);
    int space(filesystem_space &);
    int mkdir(name, unsigned);
    int remove(name, bool directory);
    int rename(name, name, bool replace);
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
