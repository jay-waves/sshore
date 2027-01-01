#include "mount_options.hpp"
#include "mount_loop.hpp"
#include "mount_state.hpp"
#include "mount_prefetch.hpp"
#include "sfs_client.hpp"
#include "ssh_channel_stream.hpp"
#include <format>
#include <boost/capy/concept/stream.hpp>
#include <semaphore>

#include <algorithm>
#include <atomic>
#include <cerrno>
#include <chrono>
#include <fcntl.h>
#include <stdexcept>
#include <variant>

namespace ssho {
namespace {
using namespace std::chrono_literals;
namespace msg = sfs::msg;
using sfs::op;
using sfs::request;
using sfs::response;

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
    case sfs::code::ok: return 0;
    case sfs::code::missing: return -ENOENT;
    case sfs::code::denied: return -EACCES;
    case sfs::code::exists: return -EEXIST;
    case sfs::code::unsupported: return -EOPNOTSUPP;
    default: return -EIO;
    }
}

struct pipe_input {
    auto operator()(mount_pipes &pipes, capy::mutable_buffer b) const { return pipes.read_some(b); }
};

// Only stdio benefits from reading past the frame header. Preserve any
// following notification for idle polls.
template<class Reader> struct pipe_stream {
    mount_pipes &pipes;
    [[no_unique_address]] Reader reader;
    arr<char, 512> buffer{};
    str_view pending{};

    void cancel() { pipes.cancel(); }
    int available() { return pending.empty() ? stdin_available() : 1; }

    task<results<usize>> read_some(const auto &buffers) {
        capy::mutable_buffer b(*capy::buffer_sequence_begin(buffers));
        if (pending.empty()) {
            if (pipes.closed()) co_return {errors::operation_canceled, 0};
            const bool direct = b.size() >= buffer.size();
            auto dest = direct ? b : capy::mutable_buffer(buffer.data(), buffer.size());
            auto [ec, n] = co_await reader(pipes, dest);
            if (ec) co_return {ec, 0};
            if (!n) co_return {errors::io_error, 0};
            if (direct) co_return {error_code{}, n};
            pending = {buffer.data(), n};
        }
        auto n = pending.copy(static_cast<char *>(b.data()), b.size());
        pending.remove_prefix(n);
        co_return {error_code{}, n};
    }

    auto write_some(const auto &buffers) { return pipes.write_some(buffers); }
};

template<class Stream>
    requires capy::Stream<std::remove_reference_t<Stream>>
struct endpoint {
    static constexpr bool serial = !std::is_same_v<Stream, ssh_channel_stream &>;
    Stream stream;
    sfs::client<std::remove_reference_t<Stream>> peer;

    endpoint(Stream source, auto notify)
        : stream(std::forward<Stream>(source)), peer(stream, std::move(notify)) {}
};
} // namespace

struct mount_client::state::connection {
    mount_loop &runner;
    using ssh_link = endpoint<ssh_channel_stream &>;
    using pipe_link = endpoint<pipe_stream<pipe_input>>;
    using filtered_link = endpoint<pipe_stream<mount_loop::reader *>>;
    std::variant<ssh_link, pipe_link, filtered_link> transport;
    std::atomic_bool failed{};
    std::atomic<usize> pending{};

    template<class Stream>
    connection(state &owner, mount_loop &loop, Stream &&stream)
        : runner(loop), transport(std::in_place_type<endpoint<Stream>>, std::forward<Stream>(stream),
                                  [&owner](str_view dir) { owner.changed(dir); }) {}

    bool ssh() const { return std::holds_alternative<ssh_link>(transport); }

    // The session lease serializes admissions. Only its holder can wait for
    // capacity. Returning credits must never require that lease.
    struct reservation {
        std::atomic<usize> &used;
        usize count;

        reservation(std::atomic<usize> &used, usize count) : used(used), count(count) {
            for (auto n = used.load(); n > sfs::window - count; n = used.load())
                used.wait(n);
            used += count;
        }
        reservation(const reservation &) = delete;
        ~reservation() {
            used -= count;
            used.notify_one();
        }
    };

    bool drive(auto make_work, session_queue::lease *owner = nullptr, usize count = 1) {
        if (count > sfs::window) return false;
        {
            // Exclusive operations drain prior work by reserving the entire window.
            reservation slots(pending, owner ? count : sfs::window);
            if (failed) return false;
            std::binary_semaphore done{0};
            runner.submit_rpc(make_work, ssh(), [this, &done](auto result) noexcept {
                if (operation_failed(result)) {
                    failed = true;
                    std::visit([](auto &link) { link.stream.cancel(); }, transport);
                }
                done.release();
            });
            if (owner) owner->unlock();
            done.acquire();
        }
        // A queued mutation may already own the lease and be waiting for our slots.
        if (owner) *owner = owner->mutex()->acquire(count > 1);
        return !failed;
    }
};

bool mount_client::state::over_ssh() const noexcept {
    return wire->ssh();
}

mount_client::mount_client(mount_loop &loop, ssh_channel_stream &channel,
                           const str &path, bool rw, str_view scope)
    : impl(std::make_unique<state>()) {
    if (!valid_mount_root(path)) throw std::invalid_argument("Invalid mount root");
    impl->wire = std::make_unique<state::connection>(*impl, loop, channel);
    impl->writable = rw;
    initialize(std::format("S{}{}{}", scope, rw ? 'w' : 'r', path));
}

mount_client::mount_client(mount_loop &loop) : impl(std::make_unique<state>()) {
    impl->wire = loop.read_filter
        ? std::make_unique<state::connection>(*impl, loop, pipe_stream{loop.pipes, loop.read_filter})
        : std::make_unique<state::connection>(*impl, loop, pipe_stream{loop.pipes, pipe_input{}});
    initialize("peer");
}

const str &mount_client::remote_root() const { return impl->root; }
const str &mount_client::remote_hostname() const { return impl->hostname; }
const str &mount_client::remote_home() const { return impl->home; }
bool mount_client::uses_windows_paths() const { return impl->windows_paths; }
bool mount_client::read_write() const { return impl->writable; }

int mount_client::state::exchange(std::span<request> batch, const callback &consume, session_queue::lease *owner) {
    if (wire->failed) return -EIO;
    const auto epoch = generation;
    auto receive = [&](u32 i, response r) {
        if (batch[i].code() == op::watch)
            watched(status(r) == 0 && generation == epoch);
        else
            consume(i - (batch.front().code() == op::watch), r);
        r.finish();
    };
    auto work = [&] {
        return std::visit([&](auto &link) {
            return link.peer.exchange(batch, receive, link.serial);
        }, wire->transport);
    };
    return wire->drive(work, over_ssh() && writable ? owner : nullptr, batch.size()) ? 0 : -EIO;
}

int mount_client::state::call(request req, const callback &consume) {
    return call({}, std::move(req), consume);
}

int mount_client::state::call(opt<request> subscription, request req, const callback &consume, session_queue::lease *owner) {
    int rc{};
    auto receive = [&](u32 i, response &r) {
        if (r.kind == sfs::result::status) {
            rc = status(r);
            if (!rc && consume) throw std::runtime_error("missing RPC result");
        } else if (consume) consume(i, r);
    };
    if (!subscription) {
        if (auto error = exchange({&req, 1}, receive, owner)) return error;
    } else {
        arr batch{std::move(*subscription), std::move(req)};
        if (auto error = exchange(batch, receive, owner)) return error;
    }
    return rc;
}

bool mount_client::state::poll_events() {
    if (wire->failed) return false;
    if (!watches) return true;
    for (usize i = 0; i < 2 * watch_limit; ++i) {
        int ready = std::visit([](auto &link) { return link.stream.available(); }, wire->transport);
        if (!ready) return true;
        auto read = [&] {
            return std::visit([](auto &link) { return link.peer.read_event(); }, wire->transport);
        };
        if (ready < 0 || !wire->drive(read)) return false;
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

void mount_client::state::read_identity(str_view identity) {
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
    if (impl->call(sfs::hello(request, !impl->writable, true, true), [&](u32, response &r) {
            auto [identity, capabilities] = r.decode<sfs::ready>();
            impl->read_identity(identity);
            if (capabilities == 1 && !impl->writable) impl->watches.emplace();
            else if (capabilities == 2 && impl->writable) impl->leases = true;
            else if (capabilities) throw std::runtime_error("invalid mount capabilities");
        }))
        throw std::runtime_error("Cannot initialize mount RPC");
    auto top = resolve("/");
    if (!top || top->name != "/" || !top->info.directory)
        throw std::runtime_error("Cannot resolve exported root");
    if (!impl->writable)
        impl->cache.remember("/", top->info);
}

expected<entry, int> mount_client::resolve(const str &path) {
    if (path.empty() || path.contains('\0'))
        return std::unexpected(-EINVAL);
    auto guard = impl->queue.acquire();
    entry value{};
    int rc = impl->call(sfs::lookup_request(sfs::lookup::canonical, path), [&](u32, response &r) {
        value.name = r.string();
        auto info = describe(r);
        if (!info || !valid_export_path(value.name)) throw std::runtime_error("invalid mount entry");
        value.info = *info;
    });
    if (rc) return std::unexpected(rc);
    return value;
}

opt<str> mount_client::change_scope(str_view key, str_view path) {
    auto guard = impl->queue.acquire();
    // Revocation closes the grant's handles on the exporter. Do not piggyback
    // one of those closes on the next OPEN from an unrelated grant.
    if (path.empty()) {
        impl->inline_file = 0;
        if (auto pending = std::exchange(impl->pending_close, 0))
            impl->call(msg::close{pending});
    }
    str resolved;
    if (impl->call(msg::scope{key, path}, [&](u32, response &r) {
            resolved = r.string();
        })) return {};
    if (path.empty() ? !resolved.empty() : !valid_resolved_root(resolved))
        throw std::runtime_error("Invalid mount scope response");
    impl->invalidate({});
    impl->invalidate_reads();
    return resolved;
}

bool mount_client::mounted(const str &point) {
    auto guard = impl->queue.acquire();
    return !impl->call(msg::mounted{point});
}

bool mount_client::connected() {
    if (impl->over_ssh()) (void)resolve("/");
    auto guard = impl->queue.acquire();
    return !impl->wire->failed;
}

expected<bool, int> mount_client::match_sha256(const str &path, const arr<u8, 32> &digest) {
    auto guard = impl->queue.acquire();
    bool match{};
    int rc = impl->call(msg::match{path, {reinterpret_cast<const char *>(digest.data()), 32}},
                  [&](u32, response &r) { match = r.number<u8>() == 1; });
    if (rc) return std::unexpected(rc);
    return match;
}

int mount_client::stat(const str &path, attrs &info) {
    auto guard = impl->queue.acquire();
    if (!impl->poll_events())
        return -EIO;
    auto subscription = impl->watch(mount_parent(path));
    const auto epoch = impl->generation;
    if (auto hit = impl->writable || subscription ? nullptr : impl->cache.find(path)) {
        if (!*hit)
            return -ENOENT;
        info = **hit;
        return 0;
    }
    opt<attrs> value;
    int rc = impl->call(std::move(subscription), sfs::lookup_request(sfs::lookup::link, path),
                  [&](u32, response &r) { value = describe(r); }, &guard);
    if (rc) {
        if (!impl->writable && epoch == impl->generation && rc == -ENOENT)
            impl->cache.remember(path, {});
        return rc;
    }
    if (!value)
        return -EOPNOTSUPP;
    info = *value;
    if (!impl->writable && epoch == impl->generation)
        impl->cache.remember(path, info);
    return 0;
}

int mount_client::readlink(const char *path, char *out, size_t capacity) {
    if (!capacity)
        return -EINVAL;
    auto guard = impl->queue.acquire();
    return impl->call(sfs::lookup_request(sfs::lookup::target, path), [&](u32, response &r) {
        out[r.string().copy(out, capacity - 1)] = 0;
    });
}

u64 mount_client::metadata_epoch() {
    auto guard = impl->queue.acquire();
    return impl->generation;
}

void mount_client::start_prefetch() {
    if (!impl->writable)
        impl->prefetch = std::make_unique<state::directory_prefetch>(*impl);
}

void mount_client::stop_prefetch() {
    impl->prefetch.reset();
}

mount_client::list_result mount_client::list(const str &path) {
    auto items = impl->load_list(path, {});
    // A foreground caller can join a batch just as the user switches directories.
    while (!items && items.error() == -ECANCELED)
        items = impl->load_list(path, {});
    if (items && impl->prefetch)
        impl->prefetch->schedule(path, **items);
    return items;
}

mount_client::list_result mount_client::state::load_list(const str &path, std::stop_token stop) {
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
    auto guard = impl->queue.acquire();
    return impl->read_directory(path, nullptr, {}, {});
}

int mount_client::state::read_directory(const str &path, listing *items, std::stop_token stop,
                                 opt<request> subscription) {
    const auto epoch = generation;
    const auto prefix = path.ends_with('/') ? path : path + '/';
    bool found{};
    int rc = call(std::move(subscription), msg::list{path}, [&](u32, response &r) {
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
    if (!impl->writable && flags != O_RDONLY) return -EROFS;
    auto guard = impl->queue.acquire();
    if (flags & O_TRUNC) impl->invalidate_reads();
    auto subscription = impl->watch(mount_parent(path));
    const auto epoch = impl->generation;
    u32 access = flags & O_RDWR ? sfs::read | sfs::write : flags & O_WRONLY ? sfs::write : sfs::read;
    if (flags & O_CREAT) access |= sfs::create;
    if (flags & O_EXCL) access |= sfs::exclusive;
    if (flags & O_TRUNC) access |= sfs::truncate;
    if (flags & O_APPEND) access |= sfs::append;
    file_id file{};
    opt<attrs> info;
    const bool preload = use == intent::data && (!impl->writable || (impl->leases && access == sfs::read));
    const auto expiry = steady_clock::now() + read_lease;
    if (preload) access |= sfs::prefetch;
    auto req = sfs::open_file(path, access, mode, impl->pending_close);
    if (preload) impl->pending_close = 0;
    int rc = impl->call(std::move(subscription), std::move(req), [&](u32, response &r) {
        file = r.number<u64>();
        if (!file) throw std::runtime_error("invalid file handle");
        info = describe(r);
        const auto version = impl->leases ? r.number<u64>() : 0;
        if (preload && !r.body.empty()) {
            if (!info || r.body.size() != info->filesize || r.body.size() > sfs::inline_limit)
                throw std::runtime_error("invalid inline file");
            if (impl->leases) {
                if (impl->accept_grant(version) && steady_clock::now() < expiry)
                    impl->reads.publish(file, 0, vec<char>(r.body.begin(), r.body.end()), 0, expiry);
            } else if (epoch == impl->generation) {
                impl->reads.remember(file, 0, r.body);
                impl->inline_file = file;
            }
            r.body = {};
        }
    });
    if (rc) return rc;
    if (!info || info->directory) {
        impl->call(msg::close{file});
        return info ? -EISDIR : -EOPNOTSUPP;
    }
    if (!impl->writable && epoch == impl->generation) impl->cache.remember_file(file, *info);
    if (impl->watches) impl->handle_dirs.emplace(file, mount_parent(path));
    handle = file;
    return 0;
}

int mount_client::space(filesystem_space &out) {
    auto guard = impl->queue.acquire();
    if (!impl->poll_events())
        return -EIO;
    const auto epoch = impl->generation;
    if (!impl->writable && steady_clock::now() < impl->volume_expires) {
        out = impl->volume;
        return 0;
    }
    int rc = impl->call(msg::space{"/"}, [&](u32, response &r) {
        arr<u64, 11> v;
        for (auto &x : v) x = r.number<u64>();
        out = {v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7], v[10]};
    });
    if (rc) return rc;
    if (!impl->writable && epoch == impl->generation) {
        impl->volume = out;
        impl->volume_expires = steady_clock::now() + 2s;
    }
    return 0;
}

int mount_client::fstat(file_id handle, attrs &info) {
    auto guard = impl->queue.acquire();
    if (!impl->poll_events())
        return -EIO;
    const auto epoch = impl->generation;
    if (auto hit = impl->writable ? nullptr : impl->cache.file(handle)) {
        info = *hit;
        return 0;
    }
    opt<request> subscription;
    if (auto it = impl->handle_dirs.find(handle); it != impl->handle_dirs.end())
        subscription = impl->watch(it->second);
    opt<attrs> value;
    int rc = impl->call(std::move(subscription), msg::fstat{u8(sfs::lookup::handle), handle},
                  [&](u32, response &r) { value = describe(r); }, &guard);
    if (rc) return rc;
    if (!value)
        return -EIO;
    info = *value;
    if (!impl->writable && epoch == impl->generation)
        impl->cache.remember_file(handle, info);
    return 0;
}

int mount_client::sync(file_id handle) {
    auto guard = impl->queue.acquire();
    return impl->call(msg::sync{handle});
}

int mount_client::mkdir(const char *path, unsigned) {
    if (!impl->writable) return -EROFS;
    auto guard = impl->queue.acquire();
    return impl->call(msg::mkdir{sfs::directory, path});
}

int mount_client::remove(const char *path, bool directory) {
    if (!impl->writable) return -EROFS;
    auto guard = impl->queue.acquire();
    return impl->call(msg::remove{directory, path});
}

int mount_client::rename(const char *from, const char *to, bool replace) {
    if (!impl->writable) return -EROFS;
    auto guard = impl->queue.acquire();
    return impl->call(msg::rename{replace, from, to});
}

int mount_client::truncate(const char *path, u64 size, file_id file) {
    attribute_update change{};
    change.size = size;
    return setattr(path, file, change);
}

int mount_client::setattr(const char *path, file_id file, attribute_update change, attrs *updated) {
    if (!impl->writable) return -EROFS;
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
    u32 fields = (change.size ? sfs::attr_size : 0) | (change.mode ? sfs::attr_mode : 0) |
                 (change.atime || change.mtime ? sfs::attr_times : 0);
    msg::setattr req{
        .options = options, .handle = file, .path = file ? str_view{} : str_view(path),
        .flags = fields, .size = change.size.value_or(0), .mode = change.mode.value_or(0) & 07777,
        .atime = change.atime.value_or(0), .mtime = change.mtime.value_or(0)
    };
    auto guard = impl->queue.acquire();
    opt<attrs> value;
    if (change.size) impl->invalidate_reads();
    int rc = impl->call(req, [&](u32, response &r) { value = describe(r); });
    if (rc || !updated) return rc;
    if (!value) return -EIO;
    *updated = *value;
    return 0;
}

void mount_client::close(file_id handle) {
    auto guard = impl->queue.acquire();
    impl->handle_dirs.erase(handle);
    impl->cache.forget(handle);
    impl->reads.forget(handle);
    // At most one read-only handle survives until the next OPEN or disconnect.
    if (handle && handle == impl->inline_file && !impl->pending_close) {
        impl->pending_close = handle;
        return;
    }
    impl->call(msg::close{handle});
}
} // namespace ssho
