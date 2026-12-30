#include "mount_options.hpp"
#include "mount_io.hpp"
#include "probes.hpp"
#include "mount_watch.hpp"
#include "mount_prefetch.hpp"
#include "fs_rpc_client.hpp"
#include "ssh_channel_stream.hpp"
#include <boost/capy/when_any.hpp>
#include <boost/capy/ex/work_guard.hpp>
#include <semaphore>
#include <thread>
#include <boost/corosio/delay.hpp>

#include <algorithm>
#include <atomic>
#include <cerrno>
#include <chrono>
#include <fcntl.h>
#include <stdexcept>

namespace ssho {
namespace {
using namespace std::chrono_literals;
using rpc::op;
using rpc::request;
using rpc::response;

opt<attrs> describe(response &r) {
    auto a = r.attributes();
    auto type = a.mode & 0170000;
    bool link = type == 0120000;
    if (type != 0040000 && type != 0100000 && !(link && expose_symlinks))
        return {};
    return attrs{a.size, a.mtime, type == 0040000, a.atime, a.mode & 07777, link};
}

int status(response &r) {
    auto code = r.number();
    switch (code) {
    case rpc::code::ok: return 0;
    case rpc::code::missing: return -ENOENT;
    case rpc::code::denied: return -EACCES;
    case rpc::code::exists: return -EEXIST;
    case rpc::code::unsupported: return -EOPNOTSUPP;
    default: return -EIO;
    }
}

struct mount_stream {
    ssh_channel_stream *channel{};
    int (*input)(void *, u32){};

    void cancel() { if (channel) channel->cancel(); }
    // A pipe read usually contains the header and the whole metadata reply.
    // Keep any following notification visible to idle polls.
    arr<char, 512> buffer;
    str_view pending;
    int available() { return pending.empty() ? (channel ? channel->available() : stdin_available()) : 1; }

    task<results<usize>> read_some(const auto &buffers) {
        if (channel) co_return co_await channel->read_some(buffers);
        capy::mutable_buffer b(*capy::buffer_sequence_begin(buffers));
        if (pending.empty()) {
            bool direct = b.size() >= buffer.size();
            SSHO_ZONE("Mount pipe read", direct ? b.size() : buffer.size());
            int n = direct ? input(b.data(), u32(b.size())) : input(buffer.data(), u32(buffer.size()));
            if (n <= 0) co_return {std::make_error_code(std::errc::io_error), 0};
            if (direct) co_return {error_code{}, usize(n)};
            pending = {buffer.data(), usize(n)};
        }
        auto n = pending.copy(static_cast<char *>(b.data()), b.size());
        pending.remove_prefix(n);
        co_return {error_code{}, n};
    }
    task<results<usize>> write_some(const auto &buffers) {
        if (channel) co_return co_await channel->write_some(buffers);
        capy::const_buffer b(*capy::buffer_sequence_begin(buffers));
        SSHO_ZONE("Mount pipe write", b.size());
        if (write_mount_stream(b.data(), u32(b.size()), nullptr, 0))
            co_return {std::make_error_code(std::errc::io_error), 0};
        co_return {error_code{}, b.size()};
    }
};
} // namespace

struct mount_client::connection {
    mount_stream stream;
    rpc::client<mount_stream> peer;
    std::atomic_bool failed{};
    file_id inline_file{}, pending_close{};
    std::atomic<usize> pending{};
    // Keep the executor alive between requests, including idle watch polls.
    capy::work_guard<csio::io_context::executor_type> guard;
    std::jthread loop;

    explicit connection(mount_client &owner)
        : peer(stream, [&owner](str_view dir) { owner.changed(dir); }),
          guard(owner.context.get_executor()), loop([&ctx = owner.context] { ctx.run(); }) {}

    ~connection() { guard.reset(); }

    // when_any races successful completions. A transport error must also
    // finish immediately so reconnect does not wait for the deadline.
    static task<results<>> complete(task<results<>> work, error_code &result) {
        auto [ec] = co_await std::move(work);
        result = ec;
        co_return {error_code{}};
    }
    task<results<>> bounded(task<results<>> work) {
        error_code ec;
        auto winner = co_await capy::when_any(complete(std::move(work), ec), csio::delay(30s));
        if (winner.index() != 1) co_return {std::make_error_code(std::errc::timed_out)};
        co_return {ec};
    }
    bool drive(csio::io_context &context, auto make_work, session_queue::lease *owner = nullptr,
               usize count = 1) {
        // Admission runs under the session lock. Mutations and handle lifetime
        // changes drain earlier reads; completions never need that lock.
        const auto limit = owner ? rpc::window - count : 0;
        for (auto n = pending.load(); n > limit; n = pending.load())
            pending.wait(n);
        if (failed) return false;
        std::binary_semaphore done{0};
        pending += count;
        try {
            capy::run_async(context.get_executor(), [this, count, &done](auto result) noexcept {
                bool error;
                if constexpr (std::is_same_v<decltype(result), std::exception_ptr>)
                    error = bool(result);
                else
                    error = bool(std::get<0>(result));
                if (error) {
                    failed = true;
                    stream.cancel();
                }
                pending -= count;
                pending.notify_all();
                done.release();
            })(stream.channel ? bounded(make_work()) : make_work());
        } catch (...) {
            pending -= count;
            throw;
        }
        if (owner) owner->unlock();
        done.acquire();
        if (owner) *owner = owner->mutex()->acquire(count > 1);
        return !failed;
    }
};

bool mount_client::over_ssh() const noexcept {
    return wire->stream.channel != nullptr;
}

mount_client::mount_client(csio::io_context &ctx, ssh_channel_stream &channel,
                           const str &path, bool rw, str_view scope)
    : context(ctx), wire(std::make_unique<connection>(*this)), writable(rw) {
    if (!valid_mount_root(path)) throw std::invalid_argument("Invalid mount root");
    wire->stream.channel = &channel;
    initialize((scope.empty() ? str{} : "S" + str(scope)) + (rw ? "w" : "r") + path);
}

mount_client::mount_client(csio::io_context &ctx, int (*input)(void *, u32))
    : context(ctx), wire(std::make_unique<connection>(*this)), writable(false) {
    wire->stream.input = input;
    initialize("peer");
}

int mount_client::exchange(std::span<request> batch, const callback &consume, session_queue::lease *owner) {
    if (wire->failed) return -EIO;
    const auto epoch = generation;
    auto receive = [&](u32 i, response r) {
        if (batch[i].code() == op::watch)
            watched(status(r) == 0 && generation == epoch);
        else
            consume(i - (batch.front().code() == op::watch), r);
        r.finish();
    };
    auto work = [&] { return wire->peer.exchange(batch, receive, !over_ssh()); };
    return wire->drive(context, work, over_ssh() && writable ? owner : nullptr, batch.size()) ? 0 : -EIO;
}

int mount_client::call(request req, const callback &consume) {
    return call({}, std::move(req), consume);
}

int mount_client::call(opt<request> subscription, request req, const callback &consume, session_queue::lease *owner) {
    arr batch{subscription ? std::move(*subscription) : request(op::watch), std::move(req)};
    int rc{};
    int error = exchange(std::span(batch).subspan(!subscription), [&](u32 i, response &r) {
        if (r.kind == rpc::result::status) {
            rc = status(r);
            if (!rc && consume) throw std::runtime_error("missing RPC result");
        } else if (consume) consume(i, r);
    }, owner);
    return error ? error : rc;
}

bool mount_client::poll_events() {
    if (wire->failed) return false;
    if (!watches) return true;
    for (usize i = 0; i < 2 * watch_limit; ++i) {
        int ready = wire->stream.available();
        if (!ready) return true;
        if (ready < 0 || !wire->drive(context, [&] { return wire->peer.read_event(); })) return false;
    }
    invalidate({});
    return true;
}

mount_client::~mount_client() = default;

static str_view identity_field(str_view &fields) {
    const auto end = fields.find('\n');
    if (end == fields.npos)
        throw std::runtime_error("Missing ssho-export identity");
    auto field = fields.substr(0, end);
    fields.remove_prefix(end + 1);
    return field;
}

void mount_client::read_identity(str_view identity) {
    if (identity.size() < 3 || (identity[0] != 'r' && identity[0] != 'w') ||
        identity[1] != '0' || (over_ssh() && writable != (identity[0] == 'w')))
        throw std::runtime_error("Invalid ssho-export identity");
    writable = identity[0] == 'w';
    identity.remove_prefix(2);

    // Reverse exports have already selected their root and send only a hostname.
    hostname = over_ssh() ? identity_field(identity) : identity;
    if (hostname.empty() || hostname.size() > 255 || hostname == "." || hostname == ".." ||
        hostname.find_first_not_of("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") != str::npos)
        throw std::runtime_error("Invalid export host");
    if (!over_ssh())
        return;
    const auto platform = identity_field(identity);
    windows_paths = platform == "windows";
    if (!windows_paths && platform != "unix")
        throw std::runtime_error("Invalid export platform");
    home = identity_field(identity);
    root = identity;
    if (!valid_resolved_root(home) || !valid_resolved_root(root))
        throw std::runtime_error("Invalid export directory");
}

void mount_client::initialize(const str &request) {
    if (call(rpc::hello(request, !writable, true, true), [&](u32, response &r) {
            read_identity(r.string());
            auto capabilities = r.number();
            if (capabilities == 1 && !writable) watches = std::make_unique<subscriptions>();
            else if (capabilities == 2 && writable) leases = true;
            else if (capabilities) throw std::runtime_error("invalid mount capabilities");
        }))
        throw std::runtime_error("Cannot initialize mount RPC");
    auto top = resolve("/");
    if (!top || top->name != "/" || !top->info.directory)
        throw std::runtime_error("Cannot resolve exported root");
    if (!writable)
        cache.remember("/", top->info);
}

result<entry, int> mount_client::resolve(const str &path) {
    if (path.empty() || path.contains('\0'))
        return std::unexpected(-EINVAL);
    auto guard = queue.acquire();
    entry value{};
    int rc = call(rpc::lookup_request(rpc::lookup::canonical, path), [&](u32, response &r) {
        value.name = r.string();
        auto info = describe(r);
        if (!info || !valid_export_path(value.name)) throw std::runtime_error("invalid mount entry");
        value.info = *info;
    });
    if (rc) return std::unexpected(rc);
    return value;
}

opt<str> mount_client::change_scope(str_view key, str_view path) {
    auto guard = queue.acquire();
    // Revocation closes the grant's handles on the exporter. Do not piggyback
    // one of those closes on the next OPEN from an unrelated grant.
    if (path.empty()) {
        wire->inline_file = 0;
        if (auto pending = std::exchange(wire->pending_close, 0))
            call(request(op::close).wide(pending));
    }
    str resolved;
    if (call(request(op::scope).string(key).string(path), [&](u32, response &r) {
            resolved = r.string();
        })) return {};
    if (path.empty() ? !resolved.empty() : !valid_resolved_root(resolved))
        throw std::runtime_error("Invalid mount scope response");
    invalidate({});
    invalidate_reads();
    return resolved;
}

bool mount_client::mounted(const str &point) {
    auto guard = queue.acquire();
    return !call(request(op::mounted).string(point));
}

bool mount_client::connected() {
    if (over_ssh()) (void)resolve("/");
    auto guard = queue.acquire();
    return !wire->failed && (over_ssh() || !mount_stream_failed());
}

result<bool, int> mount_client::match_sha256(const str &path, const arr<u8, 32> &digest) {
    auto guard = queue.acquire();
    bool match{};
    int rc = call(request(op::match).string(path).string({reinterpret_cast<const char *>(digest.data()), 32}),
                  [&](u32, response &r) { match = r.number<u8>() == 1; });
    if (rc) return std::unexpected(rc);
    return match;
}

int mount_client::stat(const str &path, attrs &info) {
    auto guard = queue.acquire();
    if (!poll_events())
        return -EIO;
    auto subscription = watch(mount_parent(path));
    const auto epoch = generation;
    if (auto hit = writable || subscription ? nullptr : cache.find(path)) {
        if (!*hit)
            return -ENOENT;
        info = **hit;
        return 0;
    }
    opt<attrs> value;
    int rc = call(std::move(subscription), rpc::lookup_request(rpc::lookup::link, path),
                  [&](u32, response &r) { value = describe(r); }, &guard);
    if (rc) {
        if (!writable && epoch == generation && rc == -ENOENT)
            cache.remember(path, {});
        return rc;
    }
    if (!value)
        return -EOPNOTSUPP;
    info = *value;
    if (!writable && epoch == generation)
        cache.remember(path, info);
    return 0;
}

int mount_client::readlink(const char *path, char *out, size_t capacity) {
    if (!capacity)
        return -EINVAL;
    auto guard = queue.acquire();
    return call(rpc::lookup_request(rpc::lookup::target, path), [&](u32, response &r) {
        out[r.string().copy(out, capacity - 1)] = 0;
    });
}

u64 mount_client::metadata_epoch() {
    auto guard = queue.acquire();
    return generation;
}

void mount_client::start_prefetch() {
    if (!writable)
        prefetch = std::make_unique<directory_prefetch>(*this);
}

void mount_client::stop_prefetch() {
    prefetch.reset();
}

mount_client::list_result mount_client::list(const str &path) {
    auto items = load_list(path, {});
    // A foreground caller can join a batch just as the user switches directories.
    while (!items && items.error() == -ECANCELED)
        items = load_list(path, {});
    if (items && prefetch)
        prefetch->schedule(path, **items);
    return items;
}

mount_client::list_result mount_client::load_list(const str &path, std::stop_token stop) {
    const bool background = stop.stop_possible();
    auto guard = queue.acquire(background);
    if (stop.stop_requested())
        return std::unexpected(-ECANCELED);
    if (!poll_events())
        return std::unexpected(-EIO);
    auto subscription = watch(path);
    const auto epoch = generation;
    auto load = [&]() -> list_result {
        auto items = std::make_shared<listing>();
        if (int rc = read_directory(path, items.get(), stop, std::move(subscription)))
            return std::unexpected(rc);
        if (!writable && epoch == generation && !stop.stop_requested())
            cache.remember_list(path, items, steady_clock::now(), background);
        return items;
    };
    if (writable || subscription)
        return load();
    if (auto hit = cache.list(path, steady_clock::now(), !background))
        return hit;
    return load();
}

int mount_client::check_empty(const str &path) {
    auto guard = queue.acquire();
    return read_directory(path, nullptr, {}, {});
}

int mount_client::read_directory(const str &path, listing *items, std::stop_token stop,
                                 opt<request> subscription) {
    const auto epoch = generation;
    const auto prefix = path.ends_with('/') ? path : path + '/';
    bool found{};
    int rc = call(std::move(subscription), request(op::list).string(path), [&](u32, response &r) {
        for (auto n = r.number(); n; --n) {
            auto child = r.string();
            auto info = describe(r);
            if (child.empty() || child == "." || child == ".." || child.contains('/') || child.contains('\0'))
                continue;
            found = true;
            if (!items || !info || stop.stop_requested()) continue;
            if (!writable && !stop.stop_possible() && epoch == generation)
                cache.remember(prefix + str(child), info);
            items->push_back({str(child), *info});
        }
    });
    if (rc) return rc;
    if (stop.stop_requested()) return -ECANCELED;
    return !items && found ? -ENOTEMPTY : 0;
}

int mount_client::open(const str &path, file_id &handle, int flags, unsigned mode, intent use) {
    if (!writable && flags != O_RDONLY) return -EROFS;
    auto guard = queue.acquire();
    if (flags & O_TRUNC) invalidate_reads();
    auto subscription = watch(mount_parent(path));
    const auto epoch = generation;
    u32 access = flags & O_RDWR ? rpc::read | rpc::write : flags & O_WRONLY ? rpc::write : rpc::read;
    if (flags & O_CREAT) access |= rpc::create;
    if (flags & O_EXCL) access |= rpc::exclusive;
    if (flags & O_TRUNC) access |= rpc::truncate;
    if (flags & O_APPEND) access |= rpc::append;
    file_id file{};
    opt<attrs> info;
    const bool preload = use == intent::data && (!writable || (leases && access == rpc::read));
    const auto expiry = steady_clock::now() + read_lease;
    if (preload) access |= rpc::prefetch;
    auto req = rpc::open_file(path, access, mode, wire->pending_close);
    if (preload) wire->pending_close = 0;
    int rc = call(std::move(subscription), std::move(req), [&](u32, response &r) {
        file = r.number<u64>();
        if (!file) throw std::runtime_error("invalid file handle");
        info = describe(r);
        const auto version = leases ? r.number<u64>() : 0;
        if (preload && !r.body.empty()) {
            if (!info || r.body.size() != info->filesize || r.body.size() > rpc::inline_limit)
                throw std::runtime_error("invalid inline file");
            if (leases) {
                if (accept_grant(version) && steady_clock::now() < expiry)
                    reads.publish(file, 0, vec<char>(r.body.begin(), r.body.end()), 0, expiry);
            } else if (epoch == generation) {
                reads.remember(file, 0, r.body);
                wire->inline_file = file;
            }
            r.body = {};
        }
    });
    if (rc) return rc;
    if (!info || info->directory) {
        call(request(op::close).wide(file));
        return info ? -EISDIR : -EOPNOTSUPP;
    }
    if (!writable && epoch == generation) cache.remember_file(file, *info);
    if (watches) handle_dirs.emplace(file, mount_parent(path));
    handle = file;
    return 0;
}

int mount_client::space(filesystem_space &out) {
    auto guard = queue.acquire();
    if (!poll_events())
        return -EIO;
    const auto epoch = generation;
    if (!writable && steady_clock::now() < volume_expires) {
        out = volume;
        return 0;
    }
    int rc = call(request(op::space).string("/"), [&](u32, response &r) {
        arr<u64, 11> v;
        for (auto &x : v) x = r.number<u64>();
        out = {v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7], v[10]};
    });
    if (rc) return rc;
    if (!writable && epoch == generation) {
        volume = out;
        volume_expires = steady_clock::now() + 2s;
    }
    return 0;
}

int mount_client::fstat(file_id handle, attrs &info) {
    auto guard = queue.acquire();
    if (!poll_events())
        return -EIO;
    const auto epoch = generation;
    if (auto hit = writable ? nullptr : cache.file(handle)) {
        info = *hit;
        return 0;
    }
    opt<request> subscription;
    if (auto it = handle_dirs.find(handle); it != handle_dirs.end())
        subscription = watch(it->second);
    opt<attrs> value;
    int rc = call(std::move(subscription), request(op::lookup).byte(u8(rpc::lookup::handle)).wide(handle),
                  [&](u32, response &r) { value = describe(r); }, &guard);
    if (rc) return rc;
    if (!value)
        return -EIO;
    info = *value;
    if (!writable && epoch == generation)
        cache.remember_file(handle, info);
    return 0;
}

int mount_client::sync(file_id handle) {
    auto guard = queue.acquire();
    return call(request(op::sync).wide(handle));
}

int mount_client::mkdir(const char *path, unsigned) {
    if (!writable) return -EROFS;
    auto guard = queue.acquire();
    return call(request(op::open).number(rpc::directory).string(path));
}

int mount_client::remove(const char *path, bool directory) {
    if (!writable) return -EROFS;
    auto guard = queue.acquire();
    return call(request(op::remove).byte(directory).string(path));
}

int mount_client::rename(const char *from, const char *to, bool replace) {
    if (!writable) return -EROFS;
    auto guard = queue.acquire();
    return call(request(op::rename).byte(replace).string(from).string(to));
}

int mount_client::truncate(const char *path, u64 size, file_id file) {
    attribute_update change{};
    change.size = size;
    return setattr(path, file, change);
}

int mount_client::setattr(const char *path, file_id file, attribute_update change, attrs *updated) {
    if (!writable) return -EROFS;
    if (change.shrink_only && (!change.size || change.atime || change.mtime || change.mode || change.read_only))
        return -EINVAL;
    u32 options = 0;
    if (change.shrink_only)
        options |= update::shrink_only;
    if (change.read_only)
        options |= *change.read_only ? update::protect : update::unprotect;
    if (change.atime.has_value() != change.mtime.has_value())
        options |= change.atime ? update::omit_write : update::omit_access;

    if (file) options |= update::handle;
    u32 fields = (change.size ? rpc::attr_size : 0) | (change.mode ? rpc::attr_mode : 0) |
                 (change.atime || change.mtime ? rpc::attr_times : 0);
    request req(op::setattr);
    req.number(options);
    if (file) req.wide(file);
    else req.string(path);
    req.number(fields);
    if (change.size) req.wide(*change.size);
    if (change.mode) req.number(*change.mode & 07777);
    if (fields & rpc::attr_times) req.number(change.atime.value_or(0)).number(change.mtime.value_or(0));
    auto guard = queue.acquire();
    opt<attrs> value;
    if (change.size) invalidate_reads();
    int rc = call(std::move(req), [&](u32, response &r) { value = describe(r); });
    if (rc || !updated) return rc;
    if (!value) return -EIO;
    *updated = *value;
    return 0;
}

void mount_client::close(file_id handle) {
    auto guard = queue.acquire();
    handle_dirs.erase(handle);
    cache.forget(handle);
    reads.forget(handle);
    // At most one read-only handle survives until the next OPEN or disconnect.
    if (handle && handle == wire->inline_file && !wire->pending_close) {
        wire->pending_close = handle;
        return;
    }
    call(request(op::close).wide(handle));
}
} // namespace ssho
