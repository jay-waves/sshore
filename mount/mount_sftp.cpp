#include "mount_watch.hpp"
#include "mount_protocol.hpp"
#include <libssh/sftp.h>

#include <boost/capy/ex/run_async.hpp>
#include <boost/capy/when_any.hpp>
#include <boost/corosio/delay.hpp>
#include <algorithm>
#include <cerrno>
#include <chrono>
#include <concepts>
#include <ostream>
#include <cstdio>
#include <span>
#include <fcntl.h>
#include <stdexcept>
#include <type_traits>

namespace ssho {
namespace {
using namespace std::chrono_literals;
using std::span;
using attributes = std::unique_ptr<sftp_attributes_struct, decltype([](sftp_attributes a) { sftp_attributes_free(a); })>;
using ssh_string_ptr = std::unique_ptr<char, decltype([](char *s) { ssh_string_free_char(s); })>;

// Caller owns the session exclusively until the batch has drained.
struct transfer_result {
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

task<results<>> deadline(std::chrono::steady_clock::time_point expires) {
    auto [ec] = co_await csio::delay(expires);
    co_return {ec};
}
} // namespace

sftp_mount::sftp_mount(csio::io_context &ctx, csio::tcp_socket &sock, ssh_session session,
                       str path, bool rw, bool managed, bool windows, bool measure)
    : context(ctx), socket(&sock), sftp(sftp_new(session), sftp_free), root(std::move(path)), windows_paths(windows),
      writable(rw) {
    initialize(managed, measure);
}

// The SSH service already authenticated this stream. libssh owns only the
// SFTP codec and request table here. The caller owns the session for errors.
sftp_mount::sftp_mount(csio::io_context &ctx, ssh_session session, bool rw, bool measure)
    : context(ctx), socket(nullptr), sftp(sftp_new_channel(session, nullptr), sftp_free), root("/"), writable(rw) {
    if (!sftp)
        throw std::bad_alloc{};
    // Keep idle notifications visible to poll/PeekNamedPipe between requests.
    std::setvbuf(stdin, nullptr, _IONBF, 0);
    sftp->stream_read = [](void *data, uint32_t size) -> int {
        auto n = std::fread(data, 1, size, stdin);
        return n || !std::ferror(stdin) ? static_cast<int>(n) : SSH_ERROR;
    };
    sftp->stream_write = [](const void *data, uint32_t size) -> int {
        if (std::fwrite(data, 1, size, stdout) != size || std::fflush(stdout))
            return SSH_ERROR;
        return static_cast<int>(size);
    };
    initialize(false, measure);
}

sftp_mount::~sftp_mount() = default;

void sftp_mount::report(std::ostream &out) const {
    out << R"({"type":"mount_stats","stat_hits":)" << stats.stat_hits
        << R"(,"list_hits":)" << stats.list_hits << R"(,"read_hits":)" << stats.read_hits
        << R"(,"read_bytes":)" << stats.read_bytes << R"(,"write_bytes":)" << stats.write_bytes
        << R"(,"batches":)" << stats.batches << R"(,"write_batches":)" << stats.write_batches
        << R"(,"inflight":)" << sftp->active << R"(,"peak":)" << sftp->peak
        << R"(,"requests":[)";
    bool first = true;
    for (usize op = 0; op < std::size(sftp->totals); ++op) {
        const auto &m = sftp->totals[op];
        if (!m.started)
            continue;
        if (!first)
            out << ',';
        first = false;
        out << R"({"op":)" << op << R"(,"started":)" << m.started
            << R"(,"completed":)" << m.completed << R"(,"errors":)" << m.errors
            << R"(,"sent_bytes":)" << m.sent << R"(,"received_bytes":)" << m.received
            << R"(,"total_ns":)" << m.total_ns << R"(,"max_ns":)" << m.max_ns << '}';
    }
    out << "]}" << std::endl;
}

void sftp_mount::initialize(bool managed, bool measure) {
    if (!sftp)
        throw std::bad_alloc{};
    if (measure) {
        sftp->clock_ns = []() -> uint64_t {
            using namespace std::chrono;
            return duration_cast<nanoseconds>(steady_clock::now().time_since_epoch()).count();
        };
    }
    offer_events();
    if (sftp_init(sftp.get()) != SSH_OK)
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
    use_open_stat = !writable && sftp_extension_supported(sftp.get(), open_stat.data(), "1");
    use_update_stat = writable && sftp_extension_supported(sftp.get(), update_stat.data(), "1");
    const bool combined = sftp_extension_supported(sftp.get(), realpath_stat.data(), "1");
    attributes root_info;
    auto resolve = [&](const char *name, bool is_root) {
        if (is_root && combined) {
            root_info.reset(ssho_path_stat(sftp.get(), realpath_stat.data(), name, nullptr));
            if (!root_info)
                throw std::runtime_error("Cannot resolve SFTP root");
            return str(root_info->name);
        }
        ssh_string_ptr resolved(sftp_canonicalize_path(sftp.get(), name));
        if (!resolved)
            throw std::runtime_error("Cannot resolve SFTP directory");
        return str(resolved.get());
    };
    if (managed) {
        home = resolve(".", root == "." || root == "~");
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
    else if (combined && root == "/") {
        if (resolve("/", true) != "/")
            throw std::runtime_error("Unexpected canonical SFTP root");
    } else if (!root.starts_with('/') || (managed && root != "/")) {
        root = resolve(root.c_str(), true);
        if (windows_paths)
            root = normalize(root);
    }
    if (!root.starts_with('/'))
        throw std::runtime_error("Expected an absolute SFTP root");
    while (!root.empty() && root.back() == '/')
        root.pop_back();
    if (root_info) {
        auto value = describe(root_info.get());
        if (!value || !value->directory)
            throw std::runtime_error("Expected an SFTP root directory");
        if (!writable)
            cache.remember("/", *value);
        return;
    }
    attrs info{};
    if (stat("/", info) || !info.directory)
        throw std::runtime_error("Cannot access SFTP root directory");
}

bool sftp_mount::connected() {
    auto guard = queue.acquire();
    if (!socket)
        return !std::feof(stdin) && !std::ferror(stdin) && !std::ferror(stdout);
    const auto session = sftp->session;
    if (!ssh_is_connected(session) || (ssh_get_status(session) & (SSH_CLOSED | SSH_CLOSED_ERROR)))
        return false;
    // Drive libssh even when the filesystem is idle. An SFTP permission
    // failure is a valid response, not evidence of a lost transport.
    ssh_string_ptr home(sftp_canonicalize_path(sftp.get(), "."));
    return home || (ssh_is_connected(session) &&
                    !(ssh_get_status(session) & (SSH_CLOSED | SSH_CLOSED_ERROR)) &&
                    !ssh_channel_is_eof(sftp->channel));
}

static int status_error(sftp_session session) {
    switch (sftp_get_error(session)) {
    case SSH_FX_NO_SUCH_FILE:
    case SSH_FX_NO_SUCH_PATH: return -ENOENT;
    case SSH_FX_PERMISSION_DENIED: return -EACCES;
    case SSH_FX_FILE_ALREADY_EXISTS: return -EEXIST;
    case SSH_FX_WRITE_PROTECT: return -EROFS;
    case SSH_FX_OP_UNSUPPORTED: return -EOPNOTSUPP;
    default: return -EIO;
    }
}

int sftp_mount::error() const {
    return status_error(sftp.get());
}

result<bool, int> sftp_mount::match_sha256(const str &path, const arr<u8, 32> &digest) {
    auto guard = queue.acquire();
    if (!sftp_extension_supported(sftp.get(), match_digest.data(), "1"))
        return std::unexpected(-EOPNOTSUPP);
    const int match = ssho_match_sha256(sftp.get(), match_digest.data(), (root + path).c_str(), digest.data());
    if (match < 0)
        return std::unexpected(error());
    return match == 1;
}

int sftp_mount::stat(const str &path, attrs &info) {
    auto guard = queue.acquire();
    if (!poll_events())
        return -EIO;
    watch(path, false);
    const auto epoch = generation;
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
        if (!writable && epoch == generation && rc == -ENOENT)
            cache.remember(path, {});
        return rc;
    }
    auto value = describe(a.get());
    if (!value)
        return -EOPNOTSUPP;
    info = *value;
    if (!writable && epoch == generation)
        cache.remember(path, info);
    return 0;
}

int sftp_mount::readlink(const char *path, char *out, size_t capacity) {
    if (!capacity)
        return -EINVAL;
    auto guard = queue.acquire();
    ssh_string_ptr target(sftp_readlink(sftp.get(), (root + path).c_str()));
    if (!target)
        return error();
    std::string_view value(target.get());
    auto n = value.copy(out, capacity - 1);
    out[n] = 0;
    return 0;
}

sftp_mount::list_result sftp_mount::list(const str &path) {
    auto guard = queue.acquire();
    if (!poll_events())
        return std::unexpected(-EIO);
    watch(path, true);
    const auto epoch = generation;
    auto load = [&]() -> list_result {
        auto items = std::make_shared<listing>();
        if (int rc = read_directory(path, items.get(), guard))
            return std::unexpected(rc);
        if (!writable && epoch == generation)
            cache.remember_list(path, items);
        return items;
    };
    if (writable)
        return load();
    if (auto hit = cache.list(path)) {
        ++stats.list_hits;
        return hit;
    }
    // READDIR yields the session between entries. Never wait while holding it.
    if (auto it = pending_lists.find(path); it != pending_lists.end() && it->second.generation == epoch) {
        auto pending = it->second.future;
        guard.unlock();
        return pending.get();
    }
    // Store exceptions in the shared result so the path is retired before rethrow.
    std::packaged_task<list_result()> read(load);
    auto result = read.get_future().share();
    pending_lists.insert_or_assign(path, pending_list{epoch, result});
    read();
    if (auto it = pending_lists.find(path); it != pending_lists.end() && it->second.generation == epoch)
        pending_lists.erase(it);
    return result.get();
}

int sftp_mount::check_empty(const str &path) {
    auto guard = queue.acquire();
    return read_directory(path, nullptr, guard);
}

int sftp_mount::read_directory(const str &path, listing *items, session_queue::lease &guard) {
    const auto epoch = generation;
    std::unique_ptr<sftp_dir_struct, decltype(&sftp_closedir)> dir(
        sftp_opendir(sftp.get(), (root + path).c_str()), sftp_closedir);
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
        if (!items)
            return -ENOTEMPTY;
        if (auto info = describe(a.get())) {
            if (!writable && epoch == generation)
                cache.remember(prefix + child, info);
            items->push_back({std::move(child), *info});
        }
    }
}

int sftp_mount::open(const str &path, sftp_file &handle, int flags, unsigned mode) {
    if (!writable && flags != O_RDONLY)
        return -EROFS;
    auto guard = queue.acquire();
    watch(path, false);
    const auto epoch = generation;
    const auto name = root + path;
    // v1 has no create flags. Only read-only mounts retain handle metadata.
    if (use_open_stat) {
        sftp_file opened = nullptr;
        attributes a(ssho_path_stat(sftp.get(), open_stat.data(), name.c_str(), &opened));
        if (!a)
            return error();
        auto value = describe(a.get());
        if (!value || value->directory) {
            sftp_close(opened);
            return value ? -EISDIR : -EOPNOTSUPP;
        }
        handle = opened;
        if (epoch == generation)
            cache.remember_file(handle, *value);
    } else {
        handle = sftp_open(sftp.get(), name.c_str(), flags, mode);
    }
    if (!handle)
        return error();
    if (sftp->ssho_change)
        handle_dirs.emplace(handle, mount_parent(path));
    if (socket)
        sftp_file_set_nonblocking(handle);
    return 0;
}

// Bound request count separately from bytes for peers advertising tiny blocks.
// The blocking stdio peer must be able to return replies while we submit.
template<class Byte>
static task<transfer_result> transfer_window(csio::tcp_socket *socket, sftp_file file, u64 offset,
                                             span<Byte> data, const session_queue &queue) {
    constexpr bool writing = std::is_const_v<Byte>;
    constexpr size_t max_requests = 256;
    struct request {
        box<sftp_aio_struct, decltype(&sftp_aio_free)> aio{nullptr, sftp_aio_free};
        size_t length{};
    };
    data = data.first(std::min(data.size(), queue.budget()));
    if (data.empty())
        co_return transfer_result{};
    const auto expires = std::chrono::steady_clock::now() + 30s;
    const auto &limits = *file->sftp->limits;
    const auto block = std::min<u64>(transfer_block, writing ? limits.max_write_length : limits.max_read_length);
    if (!block)
        co_return transfer_result{-EIO, false};
    const auto count = std::min<usize>((data.size() + block - 1) / block, socket ? max_requests : 64);
    // The common 2 MiB native batch fits inline. Avoid initializing 256
    // smart pointers for each small filesystem read.
    arr<request, 8> small{};
    vec<request> large;
    if (count > small.size())
        large.resize(count);
    auto batch = large.empty() ? span(small).first(count) : span(large);
    if (sftp_seek64(file, offset) != SSH_OK)
        co_return transfer_result{-EIO, false};
    size_t sent = 0;
    int failure = 0;
    for (auto &req : batch) {
        if (sent == data.size() || (sent && queue.pending()))
            break;
        const auto length = std::min<usize>(block, data.size() - sent);
        const auto n = writing
            ? sftp_aio_begin_write(file, data.data() + sent, length, std::out_ptr(req.aio))
            : sftp_aio_begin_read(file, length, std::out_ptr(req.aio));
        if (n <= 0) {
            failure = status_error(file->sftp);
            break;
        }
        req.length = static_cast<size_t>(n);
        sent += req.length;
    }
    if (!sent)
        co_return transfer_result{failure, false};

    size_t pos = 0;
    int valid = 0;
    bool gap = false, eof = false;
    for (auto &req : batch) {
        if (!req.aio)
            break;
        auto receive = [&] {
            if constexpr (writing)
                return sftp_aio_wait_write(std::inout_ptr(req.aio));
            else
                return sftp_aio_wait_read(std::inout_ptr(req.aio), data.data() + pos, req.length);
        };
        auto n = receive();
        while (n == SSH_AGAIN) {
            if (!socket)
                co_return transfer_result{-EIO, false};
            // when_any returns index 1 for the first successful awaitable.
            auto ready = co_await capy::when_any(readable(*socket), deadline(expires));
            if (ready.index() != 1 || std::chrono::steady_clock::now() >= expires) {
                // Abandoned IDs must never accumulate on a reused connection.
                (void)socket->shutdown(csio::shutdown_both);
                co_return transfer_result{-EIO, false};
            }
            n = receive();
        }
        if constexpr (writing) {
            // Drain all acknowledgements without replaying an uncertain write.
            if (!failure && (n < 0 || static_cast<size_t>(n) != req.length))
                failure = n < 0 ? status_error(file->sftp) : -EIO;
            continue;
        }
        // Drain speculative replies, exposing only the contiguous prefix.
        if (!gap) {
            if (n < 0 && valid == 0)
                valid = -EIO;
            if (n > 0)
                valid += static_cast<int>(n);
            eof = n == 0 || (n > 0 && file->ssho_read_end);
            gap = eof || n < 0 || static_cast<size_t>(n) != req.length;
        }
        pos += req.length;
    }
    if constexpr (writing)
        co_return transfer_result{failure ? failure : static_cast<int>(sent), false};
    co_return transfer_result{valid, eof};
}

int sftp_mount::space(filesystem_space &out) {
    auto guard = queue.acquire();
    if (!poll_events())
        return -EIO;
    const auto epoch = generation;
    if (!writable && std::chrono::steady_clock::now() < volume_expires) {
        out = volume;
        return 0;
    }
    if (!sftp_extension_supported(sftp.get(), statvfs_ext.data(), "2"))
        return -EOPNOTSUPP;
    std::unique_ptr<sftp_statvfs_struct, decltype(&sftp_statvfs_free)> space(
        sftp_statvfs(sftp.get(), root.empty() ? "/" : root.c_str()), sftp_statvfs_free);
    if (!space)
        return error();
    out = {space->f_bsize, space->f_frsize, space->f_blocks, space->f_bfree, space->f_bavail,
           space->f_files, space->f_ffree, space->f_favail, space->f_namemax};
    if (!writable && epoch == generation) {
        volume = out;
        volume_expires = std::chrono::steady_clock::now() + 2s;
    }
    return 0;
}

int sftp_mount::fstat(sftp_file handle, attrs &info) {
    auto guard = queue.acquire();
    if (!poll_events())
        return -EIO;
    const auto epoch = generation;
    if (auto hit = writable ? nullptr : cache.file(handle)) {
        ++stats.stat_hits;
        info = *hit;
        return 0;
    }
    if (auto it = handle_dirs.find(handle); it != handle_dirs.end())
        watch(it->second, true);
    attributes a(sftp_fstat(handle));
    if (!a)
        return error();
    auto value = describe(a.get());
    if (!value)
        return -EIO;
    info = *value;
    if (!writable && epoch == generation)
        cache.remember_file(handle, info);
    return 0;
}

int sftp_mount::sync(sftp_file handle) {
    auto guard = queue.acquire();
    if (!sftp_extension_supported(sftp.get(), fsync_ext.data(), "1"))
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
    if (replace && !sftp_extension_supported(sftp.get(), posix_rename.data(), "1"))
        return -EOPNOTSUPP;
    return ssho_rename(sftp.get(), (root + from).c_str(), (root + to).c_str(), replace) == SSH_OK
               ? 0 : error();
}

int sftp_mount::truncate(const char *path, u64 size, sftp_file file) {
    attribute_update change{};
    change.size = size;
    return setattr(path, file, change);
}

int sftp_mount::setattr(const char *path, sftp_file file, attribute_update change, attrs *updated) {
    if (!writable)
        return -EROFS;
    auto guard = queue.acquire();
    const str name = file ? str{} : root + path;
    auto inspect = [&] { return attributes(file ? sftp_fstat(file) : sftp_stat(sftp.get(), name.c_str())); };
    auto apply = [&](sftp_attributes_struct &a, u32 options, sftp_attributes *result) {
        return ssho_set_attributes(sftp.get(), file ? nullptr : name.c_str(), file ? file->handle : nullptr,
                                   &a, result ? update_stat.data() : nullptr, options, result);
    };
    if (change.shrink_only && (!change.size || change.atime || change.mtime || change.mode || change.read_only))
        return -EINVAL;
    const bool partial_time = change.atime.has_value() != change.mtime.has_value();
    const bool combined = use_update_stat && (updated || partial_time || change.read_only || change.shrink_only);
    if (change.shrink_only && !combined) {
        auto old = inspect();
        if (!old)
            return error();
        if (!(old->flags & SSH_FILEXFER_ATTR_SIZE))
            return -EOPNOTSUPP;
        if (*change.size >= old->size) {
            if (updated) {
                auto value = describe(old.get());
                if (!value)
                    return -EIO;
                *updated = *value;
            }
            return 0;
        }
    }
    sftp_attributes_struct a{};
    if (change.size) {
        a.flags = SSH_FILEXFER_ATTR_SIZE;
        a.size = *change.size;
        // Ordinary v3 requires both timestamps. Sample mtime after truncating.
        if (!combined && change.atime && !change.mtime) {
            if (apply(a, 0, nullptr) != SSH_OK)
                return error();
            a = {};
        }
    }
    u32 options = file ? update::handle : 0;
    if (combined) {
        if (change.shrink_only)
            options |= update::shrink_only;
        if (change.read_only)
            options |= *change.read_only ? update::protect : update::unprotect;
        if (partial_time)
            options |= change.atime ? update::omit_write : update::omit_access;
    } else if (change.read_only || partial_time) {
        auto old = inspect();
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
        if (partial_time) {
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
    if (change.atime || change.mtime) {
        a.flags |= SSH_FILEXFER_ATTR_ACMODTIME;
        a.atime = change.atime.value_or(0);
        a.mtime = change.mtime.value_or(0);
    }
    attributes result;
    if (combined) {
        // A failed response can follow a successful mutation. Never replay it.
        if (apply(a, options, std::out_ptr(result)) != SSH_OK)
            return error();
    } else {
        if (a.flags && apply(a, 0, nullptr) != SSH_OK)
            return error();
        if (updated)
            result = inspect();
    }
    if (updated) {
        if (!result)
            return error();
        auto value = describe(result.get());
        if (!value)
            return -EIO;
        *updated = *value;
    }
    return 0;
}

// FUSE and WinFsp require a synchronous result. Only the session owner drives the context.
static transfer_result run_batch(csio::io_context &context, task<transfer_result> operation) {
    transfer_result batch{-EIO, false};
    capy::run_async(context.get_executor(), [&batch](auto result) noexcept {
        if constexpr (std::same_as<decltype(result), transfer_result>)
            batch = result;
    })(std::move(operation));
    context.run();
    context.restart();
    return batch;
}

int sftp_mount::write(sftp_file handle, u64 offset, const char *data, size_t size) {
    if (!writable)
        return -EROFS;
    size_t done = 0;
    while (done < size) {
        auto guard = queue.acquire(true);
        auto batch = run_batch(context, transfer_window(
            socket, handle, offset + done, span(data + done, size - done), queue));
        if (batch.count < 0)
            return batch.count;
        queue.completed(batch.count);
        ++stats.write_batches;
        stats.write_bytes += batch.count;
        done += batch.count;
    }
    return static_cast<int>(done);
}

int sftp_mount::read(sftp_file handle, u64 offset, char *out, size_t size) {
    auto guard = queue.acquire(size > 4096);
    if (!poll_events())
        return -EIO;
    const auto epoch = generation;
    if (!writable && reads.copy(handle, offset, {out, size})) {
        ++stats.read_hits;
        return static_cast<int>(size);
    }
    if (auto it = handle_dirs.find(handle); it != handle_dirs.end())
        watch(it->second, true);
    int done = 0;
    while (size) {
        ++stats.batches;
        const auto [n, eof] = run_batch(context, transfer_window(
            socket, handle, offset + done, span(out + done, size), queue));
        if (n < 0)
            return done ? done : n;
        if (!n)
            break;
        if (size > 4096)
            queue.completed(n);
        done += n;
        stats.read_bytes += n;
        size -= n;
        if (eof)
            break;
        if (size)
            queue.yield(guard, size > 4096);
    }
    if (!writable && epoch == generation)
        reads.remember(handle, offset, {out, static_cast<size_t>(done)});
    return done;
}

void sftp_mount::close(sftp_file handle) {
    auto guard = queue.acquire();
    handle_dirs.erase(handle);
    cache.forget(handle);
    reads.forget(handle);
    sftp_close(handle);
}
} // namespace ssho
