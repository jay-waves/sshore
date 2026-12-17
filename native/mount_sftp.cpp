#include "mount_sftp.hpp"
#include "snappy_frame.hpp"

#include <boost/capy/ex/run_async.hpp>
#include <boost/capy/when_any.hpp>
#include <boost/corosio/delay.hpp>
#include <algorithm>
#include <cerrno>
#include <cstring>
#include <fcntl.h>
#include <stdexcept>

namespace ssho {
namespace {
using namespace std::chrono_literals;
using attributes = std::unique_ptr<sftp_attributes_struct, decltype(&sftp_attributes_free)>;

std::optional<attrs> describe(sftp_attributes a) {
    if (a->type != SSH_FILEXFER_TYPE_DIRECTORY && a->type != SSH_FILEXFER_TYPE_REGULAR)
        return {};
    return attrs{a->size, a->mtime, a->type == SSH_FILEXFER_TYPE_DIRECTORY};
}

task<results<>> readable(csio::tcp_socket &socket) {
    auto [ec] = co_await socket.wait(csio::wait_type::read);
    co_return {ec};
}

task<results<>> deadline() {
    auto [ec] = co_await csio::delay(30s);
    co_return {ec};
}
} // namespace

sftp_mount::sftp_mount(csio::io_context &ctx, csio::tcp_socket &sock, ssh_session session,
                       std::string path, bool rw)
    : context(ctx), socket(sock), sftp(sftp_new(session), sftp_free), root(std::move(path)),
      writable(rw) {
    if (!sftp || sftp_init(sftp.get()) != SSH_OK)
        throw std::runtime_error("Cannot start SFTP subsystem");
    while (!root.empty() && root.back() == '/')
        root.pop_back();
    attrs info{};
    if (stat("/", info) || !info.directory)
        throw std::runtime_error("Cannot access SFTP root directory");
}

// A session has a single owner. Let queued metadata and small reads go first
// between batches without touching a libssh session from multiple threads.
std::unique_lock<std::mutex> sftp_mount::acquire(bool bulk) {
    if (!bulk) {
        ++foreground;
        std::unique_lock guard(lock);
        if (--foreground == 0)
            foreground.notify_all();
        return guard;
    }
    for (;;) {
        std::unique_lock guard(lock);
        const auto queued = foreground.load();
        if (!queued)
            return guard;
        guard.unlock();
        foreground.wait(queued);
    }
}

int sftp_mount::error() const {
    switch (sftp_get_error(sftp.get())) {
    case SSH_FX_NO_SUCH_FILE:
    case SSH_FX_NO_SUCH_PATH: return -ENOENT;
    case SSH_FX_PERMISSION_DENIED: return -EACCES;
    case SSH_FX_FILE_ALREADY_EXISTS: return -EEXIST;
    case SSH_FX_WRITE_PROTECT: return -EROFS;
    case SSH_FX_OP_UNSUPPORTED: return -EOPNOTSUPP;
    default: return -EIO;
    }
}

int sftp_mount::stat(const std::string &path, attrs &info) {
    auto guard = acquire();
    if (auto hit = writable ? nullptr : cache.find(path)) {
        if (!*hit)
            return -ENOENT;
        info = **hit;
        return 0;
    }
    attributes a(sftp_lstat(sftp.get(), (root + path).c_str()), sftp_attributes_free);
    if (!a) {
        const int rc = error();
        if (!writable && rc == -ENOENT)
            cache.remember(path, {});
        return rc;
    }
    auto value = describe(a.get());
    if (!value)
        return -ENOENT;
    info = *value;
    if (!writable)
        cache.remember(path, info);
    return 0;
}

int sftp_mount::list(const std::string &path, std::vector<entry> &items) {
    auto guard = acquire();
    std::unique_ptr<sftp_dir_struct, decltype(&sftp_closedir)> dir(
        sftp_opendir(sftp.get(), (root + path).c_str()), sftp_closedir);
    if (!dir)
        return error();
    const auto prefix = path.ends_with('/') ? path : path + '/';
    for (;;) {
        attributes a(sftp_readdir(sftp.get(), dir.get()), sftp_attributes_free);
        if (!a)
            return sftp_dir_eof(dir.get()) ? 0 : error();
        std::string child(a->name);
        if (child.empty() || child == "." || child == ".." || child.contains('/'))
            continue;
        if (auto info = describe(a.get())) {
            if (!writable)
                cache.remember(prefix + child, info);
            items.push_back({std::move(child), *info});
        }
    }
}

int sftp_mount::open(const std::string &path, sftp_file &handle, int flags, unsigned mode) {
    if (!writable && flags != O_RDONLY)
        return -EROFS;
    auto guard = acquire();
    handle = sftp_open(sftp.get(), (root + path).c_str(), flags, mode);
    if (!handle)
        return error();
    sftp_file_set_nonblocking(handle);
    return 0;
}

// Submit a bounded batch before waiting. libssh owns response matching and may
// cap each request below our block size according to the server's limits.
static task<read_result> read_window(csio::tcp_socket &socket, sftp_file file, uint64_t offset,
                                     std::span<char> data, const std::atomic_uint &foreground) {
    struct request {
        sftp_aio aio{};
        size_t length{};
        ~request() {
            if (aio)
                sftp_aio_free(aio);
        }
    };
    if (data.empty())
        co_return read_result{};
    std::array<request, 8> batch{};
    if (sftp_seek64(file, offset) != SSH_OK)
        co_return read_result{-EIO, false};
    size_t sent = 0;
    for (auto &req : batch) {
        if (sent == data.size() || (sent && foreground.load()))
            break;
        const auto count = std::min<size_t>(65536, data.size() - sent);
        auto n = sftp_aio_begin_read(file, count, &req.aio);
        if (n <= 0)
            break;
        req.length = static_cast<size_t>(n);
        sent += req.length;
    }
    if (!sent)
        co_return read_result{-EIO, false};

    size_t pos = 0;
    int valid = 0;
    bool gap = false, eof = false;
    for (auto &req : batch) {
        if (!req.aio)
            break;
        auto n = sftp_aio_wait_read(&req.aio, data.data() + pos, req.length);
        while (n == SSH_AGAIN) {
            // when_any returns index 1 for the first successful awaitable.
            auto ready = co_await capy::when_any(readable(socket), deadline());
            if (ready.index() != 1) {
                // Abandoned IDs must never accumulate on a reused connection.
                (void)socket.shutdown(csio::shutdown_both);
                co_return read_result{-EIO, false};
            }
            n = sftp_aio_wait_read(&req.aio, data.data() + pos, req.length);
        }
        // Drain speculative replies after a short read. Only expose a contiguous
        // prefix and seek explicitly when retrying the missing suffix.
        if (!gap) {
            if (n < 0 && valid == 0)
                valid = -EIO;
            if (n > 0)
                valid += static_cast<int>(n);
            eof = n == 0;
            gap = n < 0 || static_cast<size_t>(n) != req.length;
        }
        pos += req.length;
    }
    co_return read_result{valid, eof};
}

int sftp_mount::space(sftp_statvfs_struct &out) {
    auto guard = acquire();
    if (!sftp_extension_supported(sftp.get(), "statvfs@openssh.com", "2"))
        return -EOPNOTSUPP;
    auto stats = sftp_statvfs(sftp.get(), root.empty() ? "/" : root.c_str());
    if (!stats)
        return error();
    out = *stats;
    sftp_statvfs_free(stats);
    return 0;
}

int sftp_mount::fstat(sftp_file handle, attrs &info) {
    auto guard = acquire();
    attributes a(sftp_fstat(handle), sftp_attributes_free);
    if (!a)
        return error();
    auto value = describe(a.get());
    if (!value)
        return -EIO;
    info = *value;
    return 0;
}

int sftp_mount::write(sftp_file handle, uint64_t offset, const char *data, size_t size) {
    if (!writable)
        return -EROFS;
    size_t done = 0;
    while (done < size) {
        // Yield between acknowledgements. Another request can move this handle's offset.
        auto guard = acquire(size - done > 4096);
        if (sftp_seek64(handle, offset + done) != SSH_OK)
            return done ? int(done) : -EIO;
        auto n = sftp_write(handle, data + done, std::min<size_t>(65536, size - done));
        if (n <= 0)
            return done ? int(done) : (n ? error() : -EIO);
        done += n;
    }
    return int(done);
}

int sftp_mount::sync(sftp_file handle) {
    auto guard = acquire();
    if (!sftp_extension_supported(sftp.get(), "fsync@openssh.com", "1"))
        return -EOPNOTSUPP;
    return sftp_fsync(handle) == SSH_OK ? 0 : error();
}

int sftp_mount::mkdir(const char *path, unsigned mode) {
    if (!writable)
        return -EROFS;
    auto guard = acquire();
    return sftp_mkdir(sftp.get(), (root + path).c_str(), mode) == SSH_OK ? 0 : error();
}

int sftp_mount::remove(const char *path, bool directory) {
    if (!writable)
        return -EROFS;
    auto guard = acquire();
    auto op = directory ? sftp_rmdir : sftp_unlink;
    return op(sftp.get(), (root + path).c_str()) == SSH_OK ? 0 : error();
}

int sftp_mount::rename(const char *from, const char *to, bool replace) {
    if (!writable)
        return -EROFS;
    auto guard = acquire();
    // Never emulate atomic replacement with unlink followed by rename.
    if (replace != bool(sftp_extension_supported(sftp.get(), "posix-rename@openssh.com", "1")))
        return -EOPNOTSUPP;
    return sftp_rename(sftp.get(), (root + from).c_str(), (root + to).c_str()) == SSH_OK
               ? 0 : error();
}

int sftp_mount::truncate(const char *path, uint64_t size) {
    if (!writable)
        return -EROFS;
    auto guard = acquire();
    sftp_attributes_struct attr{};
    attr.flags = SSH_FILEXFER_ATTR_SIZE;
    attr.size = size;
    return sftp_setstat(sftp.get(), (root + path).c_str(), &attr) == SSH_OK ? 0 : error();
}

int sftp_mount::read(sftp_file handle, uint64_t offset, char *out, size_t size) {
    auto guard = acquire(size > 4096);
    if (owner == handle && offset >= start) {
        const auto delta = offset - start;
        if (delta <= cached_size && size <= cached_size - delta) {
            std::string data(cached_size, '\0');
            if (decode_snappy(cached, data)) {
                std::memcpy(out, data.data() + delta, size);
                return static_cast<int>(size);
            }
            owner = nullptr;
        }
    }
    int done = 0;
    while (size) {
        read_result batch{-EIO, false};
        capy::run_async(context.get_executor(), [&batch](auto result) noexcept {
            if constexpr (std::is_same_v<decltype(result), read_result>)
                batch = result;
        })(read_window(socket, handle, offset + done, {out + done, size}, foreground));
        context.run();
        context.restart();
        const int n = batch.count;
        if (n < 0)
            return done ? done : n;
        if (!n)
            break;
        done += n;
        size -= n;
        if (batch.eof)
            break;
        if (size) {
            guard.unlock();
            guard = acquire(size > 4096);
        }
    }
    if (!writable && done >= 4096 && done <= 131072) {
        cached = encode_snappy({out, static_cast<size_t>(done)});
        cached_size = done;
        owner = handle;
        start = offset;
    }
    return done;
}

void sftp_mount::close(sftp_file handle) {
    auto guard = acquire();
    if (owner == handle)
        owner = nullptr;
    sftp_close(handle);
}
} // namespace ssho
