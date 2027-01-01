#include "mount_cache.hpp"
#include "mount_client.hpp"
#include "mount_loop.hpp"
#include "mount_options.hpp"
#include "mount_protocol.hpp"
#include "sfs_codec.hpp"
#include "snappy_frame.hpp"


#include <algorithm>
#include <atomic>
#include <cerrno>
#include <chrono>
#include <condition_variable>
#include <cstring>
#include <fcntl.h>
#include <format>
#include <functional>
#include <list>
#include <mutex>
#include <stdexcept>
#include <thread>
#include <type_traits>

namespace ssho {
namespace {
using namespace std::chrono_literals;
namespace msg = sfs::msg;
using file_id = sfs::fid;
using sfs::op;
using sfs::request;
using sfs::response;

opt<attrs> describe(response &r) {
    auto a = r.attributes();
    auto type = a.mode & 0170000;
    bool link = type == 0120000;
    if (type != 0040000 && type != 0100000 && !(link && expose_symlinks))
        return {};
    return attrs{a.size, a.mtime, type == 0040000, a.atime, a.mode & 07777, link, a.id};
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

// Short session-state updates run under this lock. Independent RPCs release
// it while waiting. Only the wire executor schedules individual tags.
class session_queue {
    std::mutex mutex;
    std::atomic_uint interactive{};
    static constexpr usize initial = 2 << 20, maximum = 16 << 20;
    usize read_window = initial, write_window = initial;

public:
    using lease = std::unique_lock<std::mutex>;
    enum class direction { read, write };

    bool pending() const { return interactive.load() != 0; }
    usize budget(direction op) const { return op == direction::read ? read_window : write_window; }

    void completed(direction op, usize bytes) {
        auto &window = op == direction::read ? read_window : write_window;
        if (pending()) window = initial;
        else if (bytes >= window) window = std::min(maximum, window * 2);
    }

    lease acquire(bool bulk = false) {
        if (bulk) return lease(mutex);
        ++interactive;
        lease guard(mutex);
        --interactive;
        read_window = write_window = initial;
        return guard;
    }
};

} // namespace

struct mount_client::state {
    struct subscription {
        str name;
        steady_clock::time_point deadline;
        u32 tag{};
        std::shared_ptr<std::atomic_bool> dirty;
    };
    struct transfer_result {
        int count;
        bool eof;
        u64 version{};
    };
    struct background_work;
    using callback = std::function<void(u32, sfs::response &)>;

    str root{"/"}, home{"/"}, hostname;
    bool windows_paths{};
    bool writable{};
    session_queue queue;
    metadata_cache cache;
    // An engaged list means watches were negotiated. Most recently used first.
    opt<std::list<subscription>> watches;
    std::atomic_bool changed{}, reset{};
    struct watched_file { inode_key key; str watch_path; };
    hash_map<file_id, watched_file> watched_files;
    u64 generation{}, read_version{};
    bool leases{};
    filesystem_space volume{};
    steady_clock::time_point volume_expires{};
    read_cache<file_id> reads;
    file_id next_fid{1};
    file_id inline_file{}, pending_close{};
    std::mutex work_mutex;
    std::condition_variable_any ready;
    usize live_files{};
    vec<file_id> retired;
    void bind_file(file &, file_id, file_id scope, str_view parent, const attrs &, u64 epoch);
    void drain_retired();
    bool release(file_id);
    vec<sfs::request> transfers;
    str encoded_write;
    int exchange(std::span<sfs::request>, const callback &, session_queue::lease * = nullptr);
    int call(sfs::request, const callback & = {});
    int call(opt<sfs::request>, sfs::request, const callback &, session_queue::lease * = nullptr);
    template<class M, class Decode>
    auto query(M request, Decode decode) -> expected<std::invoke_result_t<Decode, response &>, int> {
        std::invoke_result_t<Decode, response &> value{};
        int rc = call(request, [&](u32, response &r) { value = decode(r); });
        if (rc) return std::unexpected(rc);
        return value;
    }

    struct address { file_id base; str_view path; };
    expected<address, int> resolve_name(name entry) const {
        if (!entry.dir) return locate(entry.path);
        if (!entry.dir->handle) return std::unexpected(-EBADF);
        if (entry.dir->impl != this) return std::unexpected(-EXDEV);
        if (entry.path.starts_with('/')) return std::unexpected(-EINVAL);
        return address{entry.dir->handle, entry.path};
    }
    address route(address target) const { return target.base ? target : locate(target.path); }
    int update_attributes(address, attribute_update, attrs *);
    bool accept_grant(u64 version);
    bool apply_changes();
    opt<sfs::request> watch(str_view);
    void watched(u32, response &);
    void invalidate(str_view, bool include_parent = true);
    int read_directory(address, listing *, std::stop_token, opt<sfs::request>);
    list_result load_list(address, std::stop_token = {});
    void invalidate_reads();
    void namespace_changed() {
        if (watches) for (auto &sub : *watches) sub.deadline = {};
        invalidate({});
        invalidate_reads();
    }
    template<class Byte>
    transfer_result transfer_window(file_id, u64 offset, std::span<Byte>, session_queue::lease * = nullptr);
    struct attachment { file_id id; str prefix; qid identity; };
    std::map<str, attachment, std::less<>> roots;
    address locate(str_view path) const;
    str attached(str_view key, file_id id, response &);

    // Stop workers, then the RPC listener, before destroying the state they use.
    mount_loop::rpc rpc;
    box<background_work> background;

    explicit state(mount_loop &);
    state(mount_loop &, ssh_channel_stream &);
};

struct mount_client::state::background_work {
    state &remote;
    directory_prefetch directories;
    vec<std::jthread> workers;

    explicit background_work(state &owner) : remote(owner), workers(owner.writable ? 1 : 4) {
        for (auto &worker : workers)
            worker = std::jthread([this](std::stop_token stop) { run(stop); });
    }

    ~background_work() {
        directories.cancel();
        for (auto &worker : workers)
            worker.request_stop();
        for (auto &worker : workers)
            worker.join();
    }

    void run(std::stop_token stop) {
        std::unique_lock lock(remote.work_mutex);
        while (remote.ready.wait(lock, stop, [&] { return !remote.retired.empty() || !directories.empty(); })) {
            if (stop.stop_requested())
                return;
            if (!remote.retired.empty()) {
                lock.unlock();
                {
                    auto guard = remote.queue.acquire();
                    remote.drain_retired();
                }
                lock.lock();
                continue;
            }
            auto [path, token] = directories.take();
            lock.unlock();
            try {
                (void)remote.load_list({0, path}, token);
            } catch (const std::exception &) {
                // A speculative failure must not terminate the mount.
            }
            lock.lock();
        }
    }
};

mount_client::state::state(mount_loop &loop) : rpc(loop) {}
mount_client::state::state(mount_loop &loop, ssh_channel_stream &stream) : rpc(loop, stream) {}

mount_client::mount_client(mount_loop &loop, ssh_channel_stream &channel,
                           const str &path, bool rw, str_view scope)
    : impl(std::make_unique<state>(loop, channel)) {
    if (!valid_mount_root(path)) throw std::invalid_argument("Invalid mount root");
    impl->writable = rw;
    initialize(path, scope);
}

mount_client::mount_client(mount_loop &loop)
    : impl(std::make_unique<state>(loop)) {
    initialize({}, {});
}

const str &mount_client::remote_root() const { return impl->root; }
const str &mount_client::remote_hostname() const { return impl->hostname; }
const str &mount_client::remote_home() const { return impl->home; }
bool mount_client::uses_windows_paths() const { return impl->windows_paths; }
bool mount_client::read_write() const { return impl->writable; }

int mount_client::state::exchange(std::span<request> batch, const callback &consume, session_queue::lease *owner) {
    const bool opening = batch.front().code() == op::watch;
    // Renewals and LRU eviction flush the previous tag in the same write
    // batch, before installing the new watch and issuing its dependent RPC.
    vec<request> renewed;
    if (opening && watches->front().tag) {
        watches->front().dirty.reset();
        renewed.reserve(batch.size() + 1);
        renewed.emplace_back(msg::flush{watches->front().tag});
        for (auto &item : batch) renewed.push_back(std::move(item));
        batch = renewed;
    }
    auto receive = [&](u32 i, response r) {
        if (batch[i].code() == op::flush) {
            if (status(r)) throw std::runtime_error("failed to flush subscription");
        } else if (batch[i].code() == op::watch) {
            watched(batch[i].tag(), r);
        } else {
            consume(i - opening - !renewed.empty(), r);
        }
        r.finish();
    };
    // The read budget bounds outstanding blocks, not the number of replies
    // that must complete together. Leave one global tag for foreground work.
    const auto depth = batch.front().code() == op::read
        ? std::clamp<usize>(queue.budget(session_queue::direction::read) / transfer_block, 1, sfs::window - 1)
        : sfs::window;
    // WATCH renewal mutates the subscription LRU in its response callback.
    if (!rpc.exchange(batch, receive, depth, opening ? nullptr : owner)) return -EIO;
    return apply_changes() ? 0 : -EIO;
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

// Only the session lease holder touches caches. The executor coalesces idle
// changes in bounded flags without acquiring the lease or waiting on callers.
bool mount_client::state::apply_changes() {
    if (!rpc.connected()) return false;
    if (!watches || !changed.exchange(false)) return true;
    if (reset.exchange(false)) {
        for (auto &sub : *watches) sub.deadline = {};
        invalidate({});
    } else {
        for (auto &sub : *watches)
            if (sub.dirty && sub.dirty->exchange(false)) invalidate(sub.name);
    }
    return true;
}

opt<sfs::request> mount_client::state::watch(str_view name) {
    if (!watches || !valid_export_path(name)) return {};
    auto &dirs = *watches;
    auto it = std::ranges::find(dirs, name, &subscription::name);
    if (it != dirs.end()) {
        dirs.splice(dirs.begin(), dirs, it);
        if (steady_clock::now() < it->deadline) return {};
    }
    auto [base, relative] = locate(name);
    if (!base) return {};
    if (it == dirs.end() && dirs.size() == watch_limit) {
        dirs.splice(dirs.begin(), dirs, std::prev(dirs.end()));
        dirs.front().name = name;
        dirs.front().dirty.reset();
    } else if (it == dirs.end()) {
        dirs.push_front({str(name)});
    }
    auto &sub = dirs.front();
    if (!sub.dirty) invalidate(sub.name, false);
    return sfs::request(msg::watch{base, relative});
}

void mount_client::state::watched(u32 tag, response &r) {
    auto &sub = watches->front();
    if (r.kind == sfs::result::status) {
        if (!status(r)) throw std::runtime_error("missing subscription tag");
        sub.tag = 0;
        sub.dirty.reset();
        sub.deadline = steady_clock::now() + 1s;
        invalidate(sub.name);
        return;
    }
    sub.tag = tag;
    sub.deadline = steady_clock::now() + 30s;
    sub.dirty = std::make_shared<std::atomic_bool>(false);
    rpc.retain(tag, [this, dirty = sub.dirty](response frame) {
        if (frame.kind == sfs::result::end) return frame.finish();
        if (frame.kind == sfs::result::status) {
            if (!status(frame)) throw std::runtime_error("missing stream error");
            reset = true;
        } else {
            auto scope = frame.number<u8>();
            if (scope > 1) throw std::runtime_error("invalid change scope");
            if (scope) reset = true;
            else *dirty = true;
        }
        frame.finish();
        changed = true;
    });
}

void mount_client::state::invalidate(str_view wire, bool include_parent) {
    ++generation;
    cache.invalidate(wire, include_parent);
    for (const auto &[fid, binding] : watched_files) {
        if (mount_subtree(wire, binding.watch_path)) {
            reads.forget(fid);
            cache.forget(binding.key);
        }
    }
    volume_expires = {};
}

mount_client::~mount_client() = default;

// Only the mount adapter translates absolute kernel names. Ordinary RPCs
// carry the most specific attachment and its relative suffix.
mount_client::state::address mount_client::state::locate(str_view path) const {
    if (!rpc.over_ssh()) return {roots.begin()->second.id, path};
    const attachment *best{};
    for (auto &[key, grant] : roots) {
        if (mount_subtree(grant.prefix, path) && (!best || grant.prefix.size() > best->prefix.size()))
            best = &grant;
    }
    if (!best) return {sfs::root_fid, path};
    auto relative = path.substr(best->prefix.size());
    if (relative.starts_with('/')) relative.remove_prefix(1);
    return {best->id, relative};
}

str mount_client::state::attached(str_view key, file_id id, response &r) {
    const auto a = r.decode<sfs::attached>();
    if (a.writable > 1 || (rpc.over_ssh() && writable != bool(a.writable)) ||
        !valid_resolved_root(a.root) || a.host.empty() || a.host.size() > 255 ||
        a.host == "." || a.host == ".." ||
        a.host.find_first_not_of("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") != str::npos)
        throw std::runtime_error("Invalid export attachment");
    if (roots.empty()) {
        writable = a.writable;
        hostname = a.host;
        home = a.home;
        root = a.root;
        windows_paths = a.platform == "windows";
        if (rpc.over_ssh() && ((!windows_paths && a.platform != "unix") || !valid_resolved_root(home)))
            throw std::runtime_error("Invalid export platform");
        if (a.features & 1) watches.emplace();
        leases = a.features & 4;
        if ((writable && watches) || (!writable && leases) || (a.features & ~7u))
            throw std::runtime_error("Invalid export features");
    }
    roots.emplace(str(key), attachment{id, mount_prefix(str(a.root), windows_paths), a.id});
    return str(a.root);
}

void mount_client::initialize(str_view name, str_view key) {
    const auto root = impl->next_fid++;
    arr batch{sfs::negotiate(!impl->writable, true, true),
              request(msg::attach{root, u8(impl->writable), name})};
    if (impl->exchange(batch, [&](u32 i, response &r) {
            if (r.kind == sfs::result::status) throw std::runtime_error("Export attachment failed");
            if (i == 0) {
                auto negotiated = r.decode<sfs::negotiated>();
                if (negotiated.revision != sfs::protocol || negotiated.msize < 2 * transfer_block ||
                    negotiated.msize > sfs::max_frame)
                    throw std::runtime_error("Unsupported shoreFS version or frame size");
            } else impl->attached(key, root, r);
        }))
        throw std::runtime_error("Cannot initialize mount RPC");
    if (impl->watches) impl->rpc.listen();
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
    auto [base, name] = impl->locate(path);
    return impl->query(msg::getattr{base, name, u8(sfs::view::canonical)}, [](response &r) {
        auto name = r.string();
        auto info = describe(r);
        if (!info || !valid_export_path(name)) throw std::runtime_error("invalid mount entry");
        return entry{str(name), *info};
    });
}

opt<str> mount_client::attach(str_view key, str_view path) {
    auto guard = impl->queue.acquire();
    if (impl->roots.contains(key)) return {};
    auto id = impl->next_fid++;
    str resolved;
    if (impl->call(msg::attach{id, u8(impl->writable), path}, [&](u32, response &r) {
            resolved = impl->attached(key, id, r);
        })) return {};
    impl->namespace_changed();
    return resolved;
}

bool mount_client::detach(str_view key) {
    auto guard = impl->queue.acquire();
    auto it = impl->roots.find(key);
    if (it == impl->roots.end() || impl->roots.size() == 1) return false;
    impl->inline_file = 0;
    if (auto pending = std::exchange(impl->pending_close, 0))
        impl->call(msg::clunk{pending});
    if (impl->call(msg::clunk{it->second.id})) return false;
    impl->roots.erase(it);
    impl->namespace_changed();
    return true;
}

bool mount_client::mounted(const str &point) {
    auto guard = impl->queue.acquire();
    return !impl->call(msg::mounted{point});
}

bool mount_client::connected() {
    if (impl->rpc.over_ssh()) (void)resolve("/");
    auto guard = impl->queue.acquire();
    return impl->rpc.connected();
}

expected<bool, int> mount_client::match_sha256(const str &path, const arr<u8, 32> &digest) {
    auto guard = impl->queue.acquire();
    auto [base, name] = impl->locate(path);
    return impl->query(msg::match{base, name, {reinterpret_cast<const char *>(digest.data()), digest.size()}},
                       [](response &r) { return r.number<u8>() == 1; });
}

int mount_client::stat(str_view path, attrs &info) {
    auto guard = impl->queue.acquire();
    if (!impl->apply_changes()) return -EIO;
    auto subscription = impl->watch(mount_parent(path));
    const auto epoch = impl->generation;
    if (!impl->writable && !subscription) {
        if (auto hit = impl->cache.find(path)) {
            if (!*hit) return -ENOENT;
            info = **hit;
            return 0;
        }
    }
    auto [base, name] = impl->locate(path);
    opt<attrs> value;
    int rc = impl->call(std::move(subscription), msg::getattr{base, name, u8(sfs::view::link)},
                        [&](u32, response &r) { value = describe(r); }, &guard);
    if (!impl->writable && epoch == impl->generation && ((!rc && value) || rc == -ENOENT))
        impl->cache.remember(path, value);
    if (rc) return rc;
    if (!value) return -EOPNOTSUPP;
    info = *value;
    return 0;
}

int mount_client::file::stat(attrs &info) {
    if (!handle) return -EBADF;
    auto guard = impl->queue.acquire();
    if (!impl->apply_changes()) return -EIO;
    const inode_key key{scope, identity.path};
    if (auto hit = impl->writable ? nullptr : impl->cache.inode(key)) {
        info = *hit;
        return 0;
    }
    opt<request> subscription;
    if (auto it = impl->watched_files.find(handle); it != impl->watched_files.end())
        subscription = impl->watch(it->second.watch_path);
    const auto epoch = impl->generation;
    opt<attrs> value;
    int rc = impl->call(std::move(subscription), msg::getattr{handle, {}, u8(sfs::view::link)},
                        [&](u32, response &r) { value = describe(r); }, &guard);
    if (rc) return rc;
    if (!value || value->id.path != identity.path) return -EIO;
    if (!impl->writable && epoch == impl->generation) impl->cache.remember_inode(key, *value);
    info = *value;
    return 0;
}

int mount_client::readlink(const char *path, char *out, size_t capacity) {
    if (!capacity)
        return -EINVAL;
    auto guard = impl->queue.acquire();
    auto [base, name] = impl->locate(path);
    return impl->call(msg::getattr{base, name, u8(sfs::view::target)}, [&](u32, response &r) {
        out[r.string().copy(out, capacity - 1)] = 0;
    });
}

u64 mount_client::metadata_epoch() {
    auto guard = impl->queue.acquire();
    impl->apply_changes();
    return impl->generation;
}

void mount_client::start_prefetch() {
    impl->background = std::make_unique<state::background_work>(*impl);
}

void mount_client::stop_prefetch() {
    impl->background.reset();
}

mount_client::list_result mount_client::list(const str &path) {
    return impl->load_list({0, path});
}

mount_client::list_result mount_client::file::list() {
    if (!handle) return std::unexpected(-EBADF);
    return impl->load_list({handle, {}});
}

mount_client::list_result mount_client::state::load_list(address target, std::stop_token stop) {
    const bool speculative = stop.stop_possible();
    auto guard = queue.acquire(speculative);
    if (stop.stop_requested()) return std::unexpected(-ECANCELED);
    if (!apply_changes()) return std::unexpected(-EIO);

    // Opened directories use their fid. Path listings and prefetch still need namespace routing.
    str_view hint = target.path;
    inode_key key{};
    if (auto it = watched_files.find(target.base); it != watched_files.end()) {
        hint = it->second.watch_path;
        key = it->second.key;
    }
    auto subscription = watch(hint);
    const auto epoch = generation;
    const bool cacheable = !writable && !hint.empty();
    directory_snapshot items;
    if (cacheable && !subscription)
        items = cache.list(hint, steady_clock::now(), !speculative, key);
    if (!items) {
        auto listing_data = std::make_shared<listing>();
        if (int rc = read_directory(target, listing_data.get(), stop, std::move(subscription)))
            return std::unexpected(rc);
        items = std::move(listing_data);
        if (cacheable && epoch == generation && !stop.stop_requested())
            cache.remember_list(hint, items, steady_clock::now(), speculative, key);
    }
    if (cacheable && !speculative && background) {
        str path(hint);
        guard.unlock();
        std::lock_guard lock(work_mutex);
        background->directories.schedule(path, *items);
        ready.notify_all();
    }
    return items;
}

int mount_client::check_empty(const str &path) {
    auto guard = impl->queue.acquire();
    return impl->read_directory({0, path}, nullptr, {}, {});
}

int mount_client::file::check_empty() {
    if (!handle) return -EBADF;
    auto guard = impl->queue.acquire();
    return impl->read_directory({handle, {}}, nullptr, {}, {});
}

int mount_client::state::read_directory(address target, listing *items, std::stop_token stop,
                                 opt<request> subscription) {
    const auto epoch = generation;
    str prefix;
    if (!target.base && !writable && !stop.stop_possible()) {
        prefix = target.path;
        if (!prefix.ends_with('/')) prefix += '/';
    }
    bool found{};
    auto [base, name] = route(target);
    int rc = call(std::move(subscription), msg::readdir{base, name}, [&](u32, response &r) {
        for (auto n = r.number(); n; --n) {
            auto child = r.string();
            auto info = describe(r);
            if (child.empty() || child == "." || child == ".." || child.contains('/') || child.contains('\0'))
                continue;
            found = true;
            if (!items || !info || stop.stop_requested()) continue;
            if (!prefix.empty() && epoch == generation)
                cache.remember(prefix + str(child), info);
            items->push_back({str(child), *info});
        }
    });
    if (rc) return rc;
    if (stop.stop_requested()) return -ECANCELED;
    return !items && found ? -ENOTEMPTY : 0;
}

int mount_client::walk(name entry, file &out, attrs *walked) {
    if (out) return -EBUSY;
    auto guard = impl->queue.acquire();
    impl->drain_retired();
    const auto id = impl->next_fid++;
    auto resolved = impl->resolve_name(entry);
    if (!resolved) return resolved.error();
    auto target = *resolved;
    const auto scope = entry.dir ? entry.dir->scope : target.base;
    const auto parent = entry.dir ? str_view{} : mount_parent(entry.path);
    auto subscription = impl->watch(parent);
    const auto epoch = impl->generation;
    opt<attrs> info;
    if (!target.base || (!entry.dir && impl->windows_paths && target.path.empty() && entry.path == "/"))
        return -EOPNOTSUPP; // Synthetic ancestors and the drive list have no native fid.
    if (!entry.dir && target.path.starts_with('/')) target.path.remove_prefix(1);
    bool partial{};
    int rc = impl->call(std::move(subscription), msg::walk{target.base, id, target.path},
                        [&](u32, response &r) {
        auto count = r.number();
        if (count > 256) throw std::runtime_error("invalid walk length");
        for (u32 i = 0; i < count; ++i) r.read<qid>();
        partial = r.body.empty();
        if (!partial) info = describe(r);
    });
    if (rc || partial) return rc ? rc : -ENOENT;
    if (!info) {
        impl->call(msg::clunk{id});
        return -EOPNOTSUPP;
    }
    const auto hint = info->directory && !entry.dir ? entry.path : parent;
    impl->bind_file(out, id, scope, hint, *info, epoch);
    if (walked) *walked = *info;
    return 0;
}

int mount_client::open(name entry, file &out, int flags, unsigned mode, attrs *opened) {
    if (!impl->writable && flags != O_RDONLY) return -EROFS;
    if (out) return -EBUSY;
    auto guard = impl->queue.acquire();
    impl->drain_retired();
    const auto id = impl->next_fid++;
    auto resolved = impl->resolve_name(entry);
    if (!resolved) return resolved.error();
    auto target = *resolved;
    const auto scope = entry.dir ? entry.dir->scope : target.base;
    const auto parent = entry.dir ? str_view{} : mount_parent(entry.path);
    if (flags & O_TRUNC) impl->invalidate_reads();
    auto subscription = impl->watch(parent);
    const auto epoch = impl->generation;
    u32 access = flags & O_RDWR ? sfs::read | sfs::write : flags & O_WRONLY ? sfs::write : sfs::read;
    if (flags & O_CREAT) access |= sfs::create;
    if (flags & O_EXCL) access |= sfs::exclusive;
    if (flags & O_TRUNC) access |= sfs::truncate;
    if (flags & O_APPEND) access |= sfs::append;
    opt<attrs> info;
    const bool preload = !impl->writable || (impl->leases && access == sfs::read);
    const auto expiry = steady_clock::now() + read_lease;
    if (preload) access |= sfs::prefetch;
    const auto previous = preload ? std::exchange(impl->pending_close, 0) : 0;
    msg::openat req{target.base, id, access, mode, target.path, previous};
    // The reader runs without the session lease. Only touch request-local data.
    vec<char> bytes;
    u64 version{};
    int rc = impl->call(std::move(subscription), std::move(req), [&](u32, response &r) {
        info = describe(r);
        if (impl->leases) version = r.number<u64>();
        if (preload && !r.body.empty()) {
            if (!info || r.body.size() != info->filesize || r.body.size() > sfs::inline_limit)
                throw std::runtime_error("invalid inline file");
            bytes.assign(r.body.begin(), r.body.end());
            r.body = {};
        }
    }, flags == O_RDONLY ? &guard : nullptr);
    if (rc) return rc;
    // Detach can drain the wire before this caller regains admission.
    if (epoch != impl->generation && scope &&
        std::ranges::none_of(impl->roots, [&](const auto &root) { return root.second.id == scope; }))
        return -ENOENT;
    if (!info || info->directory) {
        impl->call(msg::clunk{id});
        return info ? -EISDIR : -EOPNOTSUPP;
    }
    impl->bind_file(out, id, scope, parent, *info, epoch);
    if (!bytes.empty() && epoch == impl->generation) {
        if (!impl->writable) {
            impl->reads.publish(id, 0, std::move(bytes));
            impl->inline_file = id;
        } else if (impl->accept_grant(version) && steady_clock::now() < expiry) {
            impl->reads.publish(id, 0, std::move(bytes), 0, expiry);
        }
    }
    if (opened) *opened = *info;
    return 0;
}

int mount_client::space(filesystem_space &out) {
    auto guard = impl->queue.acquire();
    if (!impl->apply_changes())
        return -EIO;
    const auto epoch = impl->generation;
    if (!impl->writable && steady_clock::now() < impl->volume_expires) {
        out = impl->volume;
        return 0;
    }
    int rc = impl->call(msg::statfs{impl->roots.begin()->second.id}, [&](u32, response &r) {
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

int mount_client::file::sync() {
    if (!handle) return -EBADF;
    auto guard = impl->queue.acquire();
    return impl->call(msg::fsync{handle});
}

int mount_client::file::try_lock(lock_type type, u64 start, u64 length) {
    if (!handle) return -EBADF;
    auto guard = impl->queue.acquire();
    bool blocked{};
    int rc = impl->call(msg::lock{handle, u8(type), start, length}, [&](u32, response &r) {
        blocked = r.number<u8>() != 0;
    });
    return rc ? rc : blocked ? -EAGAIN : 0;
}

int mount_client::mkdir(name entry, unsigned mode) {
    if (!impl->writable) return -EROFS;
    auto guard = impl->queue.acquire();
    auto target = impl->resolve_name(entry);
    if (!target) return target.error();
    return impl->call(msg::mkdir{target->base, target->path, mode}, [](u32, response &r) { r.attributes(); });
}

int mount_client::remove(name entry, bool directory) {
    if (!impl->writable) return -EROFS;
    auto guard = impl->queue.acquire();
    auto target = impl->resolve_name(entry);
    if (!target) return target.error();
    return impl->call(msg::unlinkat{target->base, target->path, u8(directory)});
}

int mount_client::rename(name from, name to, bool replace) {
    if (!impl->writable) return -EROFS;
    auto guard = impl->queue.acquire();
    auto src = impl->resolve_name(from);
    if (!src) return src.error();
    auto dst = impl->resolve_name(to);
    if (!dst) return dst.error();
    return impl->call(msg::renameat{src->base, src->path, dst->base, dst->path, u8(replace)});
}

int mount_client::setattr(str_view path, attribute_update change, attrs *updated) {
    return impl->update_attributes({0, path}, change, updated);
}

int mount_client::file::setattr(attribute_update change, attrs *updated) {
    return handle ? impl->update_attributes({handle, {}}, change, updated) : -EBADF;
}

int mount_client::state::update_attributes(address object, attribute_update change, attrs *updated) {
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

    auto guard = queue.acquire();
    auto target = route(object);
    u32 fields = (change.size ? sfs::attr_size : 0) | (change.mode ? sfs::attr_mode : 0) |
                 (change.atime || change.mtime ? sfs::attr_times : 0);
    msg::setattr req{
        .base = target.base, .path = target.path, .options = options,
        .flags = fields, .size = change.size.value_or(0), .mode = change.mode.value_or(0) & 07777,
        .atime = change.atime.value_or(0), .mtime = change.mtime.value_or(0)
    };
    opt<attrs> value;
    if (change.size) invalidate_reads();
    int rc = call(req, [&](u32, response &r) { value = describe(r); });
    if (rc || !updated) return rc;
    if (!value) return -EIO;
    *updated = *value;
    return 0;
}

mount_client::file::file(file &&other) noexcept
    : impl(other.impl), handle(std::exchange(other.handle, 0)), scope(other.scope), identity(other.identity) {}

mount_client::file::~file() {
    if (!handle) return;
    // Never wait for session admission or network I/O during unwinding.
    {
        std::lock_guard lock(impl->work_mutex);
        impl->retired.push_back(handle);
    }
    impl->ready.notify_one();
}

int mount_client::file::close() {
    if (!handle) return 0;
    auto guard = impl->queue.acquire();
    const auto id = std::exchange(handle, 0);
    return impl->release(id) ? impl->call(msg::clunk{id}) : 0;
}

void mount_client::state::bind_file(file &out, file_id id, file_id scope, str_view parent,
                                    const attrs &info, u64 epoch) {
    // Each published file owns one retirement slot, so destruction cannot allocate.
    {
        std::lock_guard lock(work_mutex);
        if (live_files == retired.capacity()) retired.reserve(2 * (live_files + 1));
    }
    const inode_key key{scope, info.id.path};
    if (!writable) {
        if (epoch == generation) cache.remember_inode(key, info);
        else cache.forget(key);
        watched_files.emplace(id, watched_file{key, str(parent)});
    }
    ++live_files;
    out.impl = this;
    out.handle = id;
    out.scope = scope;
    out.identity = info.id;
}

void mount_client::state::drain_retired() {
    const auto limit = rpc.over_ssh() ? sfs::window : 8u;
    std::unique_lock lock(work_mutex);
    while (!retired.empty()) {
        transfers.clear();
        while (!retired.empty() && transfers.size() < limit) {
            const auto id = retired.back();
            retired.pop_back();
            if (release(id)) transfers.emplace_back(msg::clunk{id});
        }
        lock.unlock();
        if (!transfers.empty())
            exchange(transfers, [](u32, response &r) { (void)status(r); });
        lock.lock();
    }
}

// Return whether a standalone CLUNK is needed. Inline reads piggyback on OPENAT.
bool mount_client::state::release(file_id handle) {
    --live_files;
    if (auto it = watched_files.find(handle); it != watched_files.end()) {
        cache.forget(it->second.key);
        watched_files.erase(it);
    }
    reads.forget(handle);
    if (handle == inline_file && !pending_close) {
        pending_close = handle;
        return false;
    }
    return true;
}

namespace {
using std::span;

// Drain every speculative reply, but expose only the contiguous prefix.
struct read_prefix {
    int count{};
    bool eof{}, gap{};

    void append(std::ptrdiff_t n, size_t requested, bool last) {
        if (gap)
            return;
        if (n < 0) {
            if (!count)
                count = -EIO;
            gap = true;
            return;
        }
        count += static_cast<int>(n);
        eof = !n || last;
        gap = eof || static_cast<size_t>(n) != requested;
    }
};
} // namespace

template<class Byte>
auto mount_client::state::transfer_window(file_id file, u64 offset, span<Byte> data,
                                          session_queue::lease *owner) -> transfer_result {
    constexpr bool writing = std::is_const_v<Byte>;
    constexpr auto op = writing ? session_queue::direction::write : session_queue::direction::read;
    // Blocking pipes submit at most eight frames. Read requests and
    // write acknowledgements fit in the pipe while the other end is sending.
    auto limit = rpc.over_ssh() ? sfs::window : 8u;
    const auto budget = queue.budget(op);
    if (writing || !rpc.over_ssh() || budget < transfer_block)
        data = data.first(std::min(data.size(), budget));
    vec<sfs::request> local;
    auto &batch = owner && rpc.over_ssh() ? local : transfers;
    batch.clear();
    batch.reserve(std::clamp<usize>((data.size() + transfer_block - 1) / transfer_block, 8, limit));
    if constexpr (!writing) {
        if (auto it = watched_files.find(file); it != watched_files.end())
            if (auto sub = watch(it->second.watch_path)) batch.push_back(std::move(*sub));
    }
    if (!batch.empty() && watches->front().tag) --limit;
    const auto prefix_size = batch.size();
    usize sent{};
    while (sent < data.size() && batch.size() < limit) {
        auto n = std::min<usize>(transfer_block, data.size() - sent);
        if constexpr (writing) {
            str_view bytes(data.data() + sent, n);
            if (compress_payload(bytes, encoded_write))
                batch.push_back(sfs::write_at(file, offset + sent, encoded_write, true));
            else
                batch.push_back(sfs::write_at(file, offset + sent, bytes));
        } else {
            batch.push_back(sfs::read_at(file, offset + sent, u32(n)));
        }
        sent += n;
        if (queue.pending()) break;
    }
    // Replies can arrive out of order. Only expose the contiguous prefix.
    arr<int, sfs::window> lengths{};
    arr<bool, sfs::window> ends{};
    int failure{};
    u64 version{};
    int rc = exchange(batch, [&](u32 i, sfs::response &r) {
        if (r.kind == sfs::result::status) {
            auto code = r.number();
            if constexpr (writing) {
                if (code && !failure) failure = code == sfs::code::denied ? -EACCES : -EIO;
            } else if (code != sfs::code::eof) lengths[i] = -EIO;
            return;
        }
        if constexpr (!writing) {
            auto dst = data.subspan(i * transfer_block);
            dst = dst.first(std::min<usize>(dst.size(), transfer_block));
            auto [bytes, compressed] = r.read<sfs::block>();
            if (compressed) {
                lengths[i] = int(decompress_payload(bytes, dst));
                if (!lengths[i]) throw std::runtime_error("invalid compressed block");
            } else {
                if (bytes.size() > dst.size()) throw std::runtime_error("oversized block");
                std::memcpy(dst.data(), bytes.data(), bytes.size());
                lengths[i] = int(bytes.size());
            }
            if (leases) version = r.number<u64>();
            if (!r.body.empty()) {
                if (r.number<u8>() != 1) throw std::runtime_error("invalid end marker");
                ends[i] = true;
            }
        }
    }, owner);
    const auto blocks = batch.size() - prefix_size;
    batch.clear();
    if (rc) return {rc, false};
    if constexpr (writing) return {failure ? failure : int(sent), false};
    read_prefix prefix;
    for (usize i = 0; i < blocks; ++i)
        prefix.append(lengths[i], std::min<usize>(transfer_block, sent - i * transfer_block), ends[i]);
    return {prefix.count, prefix.eof, version};
}

bool mount_client::state::accept_grant(u64 version) {
    if (!version || version < read_version) return false;
    if (version != read_version) {
        reads.clear();
        read_version = version;
    }
    return true;
}

void mount_client::state::invalidate_reads() {
    // Different handles and hard links may refer to the same file. Invalidate
    // before sending, including when only part of a batch ultimately succeeds.
    ++generation;
    reads.clear();
}

int mount_client::file::write(u64 offset, const char *data, size_t size) {
    if (!handle) return -EBADF;
    if (!impl->writable)
        return -EROFS;
    size_t done = 0;
    while (done < size) {
        auto guard = impl->queue.acquire(true);
        impl->invalidate_reads();
        auto batch = impl->transfer_window(handle, offset + done, span(data + done, size - done));
        if (batch.count < 0)
            return batch.count;
        impl->queue.completed(session_queue::direction::write, batch.count);
        done += batch.count;
    }
    return static_cast<int>(done);
}

int mount_client::file::read(u64 offset, char *out, size_t size) {
    if (!handle) return -EBADF;
    auto guard = impl->queue.acquire(size > 4096);
    if (!impl->apply_changes())
        return -EIO;
    const auto epoch = impl->generation;
    vec<char> ahead;
    const auto requested = size;
    if (impl->reads.copy(handle, offset, {out, size}))
        return static_cast<int>(size);
    size = impl->reads.read_size(handle, offset, requested);
    if (impl->writable) impl->reads.forget(handle);
    if (size > requested) ahead = impl->reads.take_buffer(size);
    auto *dst = ahead.empty() ? out : ahead.data();
    size_t done = 0;
    const auto expiry = steady_clock::now() + read_lease;
    bool granted = !impl->writable;
    while (size) {
        const auto [n, eof, version] = impl->transfer_window(handle, offset + done, span(dst + done, size), &guard);
        if (n <= 0) {
            if (!done) return n;
            break;
        }
        if (impl->leases && epoch == impl->generation && requested <= read_limit)
            granted = impl->accept_grant(version) && steady_clock::now() < expiry;
        if (size > 4096)
            impl->queue.completed(session_queue::direction::read, n);
        done += n;
        size -= n;
        if (eof || done >= requested)
            break;
        guard.unlock();
        guard = impl->queue.acquire(size > 4096);
    }
    if (!ahead.empty()) {
        const auto delivered = std::min(done, requested);
        std::copy_n(dst, delivered, out);
        if (granted && epoch == impl->generation && done >= 4096) {
            ahead.resize(done);
            impl->reads.publish(handle, offset, std::move(ahead), impl->writable ? opt<size_t>(delivered) : std::nullopt, expiry);
        }
        return static_cast<int>(delivered);
    }
    if (granted && done >= 4096 && epoch == impl->generation) {
        if (impl->writable) impl->reads.observe(handle, offset, done);
        else impl->reads.remember(handle, offset, {out, done});
    }
    return static_cast<int>(done);
}

} // namespace ssho
