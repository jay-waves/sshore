#include "mount_sftp.hpp"

#include <boost/capy/ex/run_async.hpp>
#include <boost/capy/when_any.hpp>
#include <boost/corosio/delay.hpp>
#include <algorithm>
#include <cerrno>
#include <concepts>
#include <span>
#include <fcntl.h>
#include <stdexcept>

extern "C" int ssho_rename(sftp_session, const char *, const char *, int);
extern "C" int ssho_fsetstat(sftp_file, sftp_attributes);

namespace ssho {
namespace {
using namespace std::chrono_literals;
using detail::ssh_ptr;
using std::span;
using attributes = ssh_ptr<sftp_attributes, sftp_attributes_free>;
using directory = ssh_ptr<sftp_dir, sftp_closedir>;
using filesystem_stats = ssh_ptr<sftp_statvfs_t, sftp_statvfs_free>;

// Caller owns the session exclusively until the batch has drained.
struct read_result {
    int count;
    bool eof;
};

std::optional<attrs> describe(sftp_attributes a) {
    const bool link = a->type == SSH_FILEXFER_TYPE_SYMLINK;
    if (!link && a->type != SSH_FILEXFER_TYPE_DIRECTORY && a->type != SSH_FILEXFER_TYPE_REGULAR)
        return {};
#ifdef _WIN32
    // WinFsp must not present a link as a regular file and silently follow it on open.
    if (link)
        return {};
#endif
    return attrs{a->size, a->mtime, a->type == SSH_FILEXFER_TYPE_DIRECTORY,
                 a->atime, a->permissions & 07777, link};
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
                       str path, bool rw, bool managed, bool windows)
    : context(ctx), socket(sock), sftp(sftp_new(session)), root(std::move(path)), windows_paths(windows),
      writable(rw) {
    if (!sftp || sftp_init(sftp.get()) != SSH_OK)
        throw std::runtime_error("Cannot start SFTP subsystem");
    auto drive = [](const str &value) {
        return value.size() >= 2 && (value[0] | 32) >= 'a' && (value[0] | 32) <= 'z' && value[1] == ':';
    };
    auto normalize = [&](str value) {
        std::replace(value.begin(), value.end(), '\\', '/');
        if (drive(value)) {
            if (value.size() < 3 || value[2] != '/')
                throw std::invalid_argument("Expected an absolute drive path");
            value.insert(0, "/");
        } else if (value.starts_with("//")) {
            value.replace(0, 2, "/unc/");
        }
        return value;
    };
    auto resolve = [&](const char *name) {
        ssh_ptr<char *, ssh_string_free_char> resolved(sftp_canonicalize_path(sftp.get(), name));
        if (!resolved)
            throw std::runtime_error("Cannot resolve SFTP directory");
        return str(resolved.get());
    };
    if (managed) {
        home = resolve(".");
        windows_paths = windows_paths || drive(home) ||
                        (home.starts_with('/') && drive(home.substr(1))) ||
                        home.starts_with("/unc/") || home.starts_with("\\\\");
        if (windows_paths)
            home = normalize(home);
    }
    if (windows_paths)
        root = normalize(root);
    if (root == "~" || root.starts_with("~/"))
        root.front() = '.';
    if (managed && root == ".")
        root = home;
    else if (!root.starts_with('/') || (managed && root != "/")) {
        root = resolve(root.c_str());
        if (windows_paths)
            root = normalize(root);
    }
    if (!root.starts_with('/'))
        throw std::runtime_error("Expected an absolute SFTP root");
    while (!root.empty() && root.back() == '/')
        root.pop_back();
    attrs info{};
    if (stat("/", info) || !info.directory)
        throw std::runtime_error("Cannot access SFTP root directory");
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

int sftp_mount::stat(const str &path, attrs &info) {
    auto guard = queue.acquire();
    if (auto hit = writable ? nullptr : cache.find(path)) {
        ++stats.stat_hits;
        if (!*hit)
            return -ENOENT;
        info = **hit;
        return 0;
    }
    attributes a(sftp_lstat(sftp.get(), (root + path).c_str()));
    if (!a) {
        const int rc = error();
        if (!writable && rc == -ENOENT)
            cache.remember(path, {});
        return rc;
    }
    auto value = describe(a.get());
    if (!value)
        return -EOPNOTSUPP;
    info = *value;
    if (!writable)
        cache.remember(path, info);
    return 0;
}

int sftp_mount::readlink(const char *path, char *out, size_t capacity) {
    if (!capacity)
        return -EINVAL;
    auto guard = queue.acquire();
    ssh_ptr<char *, ssh_string_free_char> target(sftp_readlink(sftp.get(), (root + path).c_str()));
    if (!target)
        return error();
    std::string_view value(target.get());
    auto n = value.copy(out, capacity - 1);
    out[n] = 0;
    return 0;
}

int sftp_mount::list(const str &path, listing &items) {
    auto guard = queue.acquire();
    items.clear();
    if (writable)
        return read_directory(path, items, guard);
    if (auto hit = cache.list(path)) {
        ++stats.list_hits;
        guard.unlock();
        items = *hit;
        return 0;
    }
    // READDIR yields between packets. A follower must release the session
    // before waiting for the original reader to resume.
    if (auto it = pending_lists.find(path); it != pending_lists.end()) {
        auto pending = it->second;
        guard.unlock();
        const auto &result = pending.get();
        if (!result.status)
            items = *result.items;
        return result.status;
    }
    std::promise<list_result> result;
    pending_lists.emplace(path, result.get_future().share());
    auto snapshot = std::make_shared<listing>();
    const int status = read_directory(path, *snapshot, guard);
    pending_lists.erase(path);
    if (!status)
        cache.remember_list(path, snapshot);
    result.set_value({status, snapshot});
    guard.unlock();
    if (!status)
        items = *snapshot;
    return status;
}

int sftp_mount::read_directory(const str &path, listing &items, session_queue::lease &guard) {
    directory dir(sftp_opendir(sftp.get(), (root + path).c_str()));
    if (!dir)
        return error();
    const auto prefix = path.ends_with('/') ? path : path + '/';
    for (;;) {
        if (queue.pending())
            queue.yield(guard, true);
        attributes a(sftp_readdir(sftp.get(), dir.get()));
        if (!a) {
            if (!sftp_dir_eof(dir.get()))
                return error();
            return 0;
        }
        str child(a->name);
        if (child.empty() || child == "." || child == ".." || child.contains('/'))
            continue;
        if (auto info = describe(a.get())) {
            if (!writable)
                cache.remember(prefix + child, info);
            items.push_back({std::move(child), *info});
        }
    }
}

int sftp_mount::open(const str &path, sftp_file &handle, int flags, unsigned mode) {
    if (!writable && flags != O_RDONLY)
        return -EROFS;
    auto guard = queue.acquire();
    handle = sftp_open(sftp.get(), (root + path).c_str(), flags, mode);
    if (!handle)
        return error();
    sftp_file_set_nonblocking(handle);
    return 0;
}

// Submit a bounded batch before waiting. libssh owns response matching and may
// cap each request below our block size according to the server's limits.
static task<read_result> read_window(csio::tcp_socket &socket, sftp_file file, u64 offset,
                                     span<char> data, const session_queue &queue) {
    struct request {
        ssh_ptr<sftp_aio, sftp_aio_free> aio;
        size_t length{};

        auto receive(char *out) {
            return sftp_aio_wait_read(std::inout_ptr(aio), out, length);
        }
    };
    if (data.empty())
        co_return read_result{};
    arr<request, 8> batch{};
    if (sftp_seek64(file, offset) != SSH_OK)
        co_return read_result{-EIO, false};
    size_t sent = 0;
    for (auto &req : batch) {
        if (sent == data.size() || (sent && queue.pending()))
            break;
        const auto count = std::min<size_t>(65536, data.size() - sent);
        auto n = sftp_aio_begin_read(file, count, std::out_ptr(req.aio));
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
        auto n = req.receive(data.data() + pos);
        while (n == SSH_AGAIN) {
            // when_any returns index 1 for the first successful awaitable.
            auto ready = co_await capy::when_any(readable(socket), deadline());
            if (ready.index() != 1) {
                // Abandoned IDs must never accumulate on a reused connection.
                (void)socket.shutdown(csio::shutdown_both);
                co_return read_result{-EIO, false};
            }
            n = req.receive(data.data() + pos);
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
    auto guard = queue.acquire();
    if (!writable && std::chrono::steady_clock::now() < volume_expires) {
        out = volume;
        return 0;
    }
    if (!sftp_extension_supported(sftp.get(), "statvfs@openssh.com", "2"))
        return -EOPNOTSUPP;
    filesystem_stats space(sftp_statvfs(sftp.get(), root.empty() ? "/" : root.c_str()));
    if (!space)
        return error();
    out = *space;
    if (!writable) {
        volume = out;
        volume_expires = std::chrono::steady_clock::now() + 2s;
    }
    return 0;
}

int sftp_mount::fstat(sftp_file handle, attrs &info) {
    auto guard = queue.acquire();
    if (auto hit = writable ? nullptr : cache.file(handle)) {
        ++stats.stat_hits;
        info = *hit;
        return 0;
    }
    attributes a(sftp_fstat(handle));
    if (!a)
        return error();
    auto value = describe(a.get());
    if (!value)
        return -EIO;
    info = *value;
    if (!writable)
        cache.remember_file(handle, info);
    return 0;
}

int sftp_mount::write(sftp_file handle, u64 offset, const char *data, size_t size) {
    if (!writable)
        return -EROFS;
    size_t done = 0;
    while (done < size) {
        // Yield between acknowledgements. Another request can move this handle's offset.
        auto guard = queue.acquire(size - done > 4096);
        if (sftp_seek64(handle, offset + done) != SSH_OK)
            return done ? int(done) : -EIO;
        auto n = sftp_write(handle, data + done, std::min<size_t>(65536, size - done));
        if (n <= 0)
            return done ? int(done) : (n ? error() : -EIO);
        stats.write_bytes += n;
        done += n;
    }
    return int(done);
}

int sftp_mount::sync(sftp_file handle) {
    auto guard = queue.acquire();
    if (!sftp_extension_supported(sftp.get(), "fsync@openssh.com", "1"))
        return -EOPNOTSUPP;
    return sftp_fsync(handle) == SSH_OK ? 0 : error();
}

int sftp_mount::mkdir(const char *path, unsigned mode) {
    if (!writable)
        return -EROFS;
    auto guard = queue.acquire();
    return sftp_mkdir(sftp.get(), (root + path).c_str(), mode) == SSH_OK ? 0 : error();
}

int sftp_mount::remove(const char *path, bool directory) {
    if (!writable)
        return -EROFS;
    auto guard = queue.acquire();
    auto op = directory ? sftp_rmdir : sftp_unlink;
    return op(sftp.get(), (root + path).c_str()) == SSH_OK ? 0 : error();
}

int sftp_mount::rename(const char *from, const char *to, bool replace) {
    if (!writable)
        return -EROFS;
    auto guard = queue.acquire();
    // Never emulate atomic replacement with unlink followed by rename.
    if (replace && !sftp_extension_supported(sftp.get(), "posix-rename@openssh.com", "1"))
        return -EOPNOTSUPP;
    return ssho_rename(sftp.get(), (root + from).c_str(), (root + to).c_str(), replace) == SSH_OK
               ? 0 : error();
}

int sftp_mount::truncate(const char *path, u64 size, sftp_file file) {
    attribute_update change{};
    change.size = size;
    return setattr(path, file, change);
}

int sftp_mount::setattr(const char *path, sftp_file file, attribute_update change) {
    if (!writable)
        return -EROFS;
    // Keep the whole read/modify/write on one session. Writable mounts bypass all caches.
    auto guard = queue.acquire();
    const str name = file ? str{} : root + path;
    auto apply = [&](sftp_attributes_struct &a) {
        int rc = file ? ssho_fsetstat(file, &a) : sftp_setstat(sftp.get(), name.c_str(), &a);
        return rc == SSH_OK ? 0 : error();
    };
    sftp_attributes_struct a{};
    if (change.size) {
        a.flags = SSH_FILEXFER_ATTR_SIZE;
        a.size = *change.size;
        // A truncate can advance mtime. Only sample the missing mtime afterwards.
        if (change.atime && !change.mtime) {
            if (int rc = apply(a))
                return rc;
            a = {};
        }
    }
    if (change.read_only || change.atime.has_value() != change.mtime.has_value()) {
        attributes old(file ? sftp_fstat(file) : sftp_stat(sftp.get(), name.c_str()));
        if (!old)
            return error();
        if (change.read_only && old->type != SSH_FILEXFER_TYPE_DIRECTORY) {
            if (!(old->flags & SSH_FILEXFER_ATTR_PERMISSIONS))
                return -EOPNOTSUPP;
            u32 mode = old->permissions & 07777;
            u32 next = *change.read_only ? mode & ~0222u : mode | 0200u;
            if (mode != next)
                change.mode = next;
        }
        if (change.atime.has_value() != change.mtime.has_value()) {
            if (!(old->flags & SSH_FILEXFER_ATTR_ACMODTIME))
                return -EOPNOTSUPP;
            change.atime = change.atime.value_or(old->atime);
            change.mtime = change.mtime.value_or(old->mtime);
        }
    }
    if (change.mode) {
        a.flags |= SSH_FILEXFER_ATTR_PERMISSIONS;
        a.permissions = *change.mode & 07777;
    }
    if (change.atime) {
        a.flags |= SSH_FILEXFER_ATTR_ACMODTIME;
        a.atime = *change.atime;
        a.mtime = *change.mtime;
    }
    return a.flags ? apply(a) : 0;
}

// FUSE and WinFsp require a synchronous result. Only the session owner drives the context.
static read_result run_batch(csio::io_context &context, task<read_result> operation) {
    read_result batch{-EIO, false};
    capy::run_async(context.get_executor(), [&batch](auto result) noexcept {
        if constexpr (std::same_as<decltype(result), read_result>)
            batch = result;
    })(std::move(operation));
    context.run();
    context.restart();
    return batch;
}

int sftp_mount::read(sftp_file handle, u64 offset, char *out, size_t size) {
    auto guard = queue.acquire(size > 4096);
    if (!writable && reads.copy(handle, offset, {out, size})) {
        ++stats.read_hits;
        return static_cast<int>(size);
    }
    int done = 0;
    while (size) {
        ++stats.batches;
        const auto [n, eof] = run_batch(context, read_window(
            socket, handle, offset + done, {out + done, size}, queue));
        if (n < 0)
            return done ? done : n;
        if (!n)
            break;
        done += n;
        stats.read_bytes += n;
        size -= n;
        if (eof)
            break;
        if (size)
            queue.yield(guard, size > 4096);
    }
    if (!writable)
        reads.remember(handle, offset, {out, static_cast<size_t>(done)});
    return done;
}

void sftp_mount::close(sftp_file handle) {
    auto guard = queue.acquire();
    cache.forget(handle);
    reads.forget(handle);
    sftp_close(handle);
}
} // namespace ssho
