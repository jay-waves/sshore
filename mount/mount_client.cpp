#include "mount_cache.hpp"
#include "mount_client.hpp"
#include "mount_loop.hpp"
#include "mount_options.hpp"
#include "mount_protocol.hpp"
#include "sfs_client.hpp"
#include "snappy_frame.hpp"
#include "ssh_channel_stream.hpp"

#include <ankerl/unordered_dense.h>
#include <boost/capy/concept/stream.hpp>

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
#include <semaphore>
#include <stdexcept>
#include <thread>
#include <type_traits>
#include <variant>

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

// Only the lease owner touches wolfSSH or the bulk window. Let a burst of
// interactive work through before serving the next queued bulk operation.
class session_queue {
    struct tickets {
        u64 issued{}, serving{};
        bool empty() const { return issued == serving; }
    };
    arr<tickets, 2> queues{};
    std::mutex mutex;
    std::condition_variable ready;
    bool busy{};
    static constexpr unsigned foreground_burst = 32;
    unsigned foreground{};
    static constexpr usize initial = 2 << 20, maximum = 16 << 20;
    usize read_window = initial, write_window = initial;
    std::atomic_uint interactive{};

  public:
    bool pending() const { return interactive.load() != 0; }

    enum class direction { read, write };

    usize budget(direction op) const {
        return op == direction::read ? read_window : write_window;
    }

    void completed(direction op, usize bytes) {
        auto &window = op == direction::read ? read_window : write_window;
        if (pending())
            window = initial;
        else if (bytes == window)
            window = std::min(maximum, window * 2);
    }

    void lock(bool bulk = false) {
        std::unique_lock guard(mutex);
        auto &q = queues[bulk];
        const auto ticket = q.issued++;
        if (!bulk)
            ++interactive;
        ready.wait(guard, [&] {
            const bool prefer_bulk = queues[0].empty() ||
                                     (!queues[1].empty() && foreground == foreground_burst);
            return !busy && ticket == q.serving && prefer_bulk == bulk;
        });
        ++q.serving;
        if (bulk) {
            foreground = 0;
        } else {
            --interactive;
            // A queued download resumes between interactive calls. Keep its
            // next reply short, then double again once contention clears.
            read_window = queues[1].empty() ? initial : 128 << 10;
            write_window = initial;
            if (!queues[1].empty())
                ++foreground;
            else
                foreground = 0;
        }
        busy = true;
    }

    void unlock() {
        {
            std::lock_guard guard(mutex);
            busy = false;
        }
        ready.notify_all();
    }

    using lease = std::unique_lock<session_queue>;

    lease acquire(bool bulk = false) {
        lock(bulk);
        return lease(*this, std::adopt_lock);
    }

    void yield(lease &owner, bool bulk) {
        owner.unlock();
        owner = acquire(bulk);
    }
};

struct pipe_input {
    auto operator()(mount_pipes &pipes, capy::mutable_buffer b) const { return pipes.read_some(b); }
};

// Stdio can coalesce a frame header and the following payload.
template<class Reader> struct pipe_stream {
    mount_pipes &pipes;
    [[no_unique_address]] Reader reader;
    arr<char, 512> buffer{};
    str_view pending{};

    void cancel() { pipes.cancel(); }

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

    explicit endpoint(Stream source)
        : stream(std::forward<Stream>(source)), peer(stream) {}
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
    struct directory_prefetch;
    using ssh_link = endpoint<ssh_channel_stream &>;
    using pipe_link = endpoint<pipe_stream<pipe_input>>;
    using filtered_link = endpoint<pipe_stream<mount_loop::reader *>>;
    using callback = std::function<void(u32, sfs::response &)>;

    mount_loop &runner;
    std::variant<ssh_link, pipe_link, filtered_link> transport;
    std::atomic_bool failed{};
    std::atomic<usize> pending{};

    str root{"/"}, home{"/"}, hostname;
    bool windows_paths{};
    bool writable{};
    session_queue queue;
    metadata_cache cache;
    // An engaged list means watches were negotiated. Most recently used first.
    opt<std::list<subscription>> watches;
    std::atomic_bool changed{}, reset{};
    std::stop_source reader_stop;
    std::binary_semaphore reader_done{0};
    bool listening{};
    hash_map<file_id, str> handle_dirs;
    u64 generation{}, read_version{};
    bool leases{};
    filesystem_space volume{};
    steady_clock::time_point volume_expires{};
    read_cache<file_id> reads;
    sfs::fid next_fid{1};
    file_id inline_file{}, pending_close{};
    std::mutex retired_mutex;
    vec<file_id> retired;
    void drain_retired();
    bool release(file_id);
    vec<sfs::request> transfers;
    str encoded_write;
    // Stop prefetch workers before releasing the session they use.
    box<directory_prefetch> prefetch;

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
    int attributes(address, attrs &info);
    int update_attributes(address, attribute_update, attrs *);
    void listen();
    bool accept_grant(u64 version);
    bool apply_changes();
    opt<sfs::request> watch(str_view);
    void watched(u32, response &);
    void invalidate(str_view, bool include_parent = true);
    int read_directory(const str &, listing *, std::stop_token, opt<sfs::request>);
    list_result load_list(const str &, std::stop_token);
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


    template<class Stream>
    state(mount_loop &loop, Stream &&stream)
        : runner(loop), transport(std::in_place_type<endpoint<Stream>>, std::forward<Stream>(stream)) {}
    ~state();

    bool over_ssh() const noexcept { return std::holds_alternative<ssh_link>(transport); }

    // TODO(tag admission): move the window to sfs::client. Suspend on credits
    // before taking the writer lock. Keep blocking waits at the kernel adapter
    // boundary only. Mutation barriers must still drain conflicting operations.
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
            runner.submit_rpc(make_work, over_ssh(), [this, &done](auto result) noexcept {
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

struct mount_client::state::directory_prefetch {
    static constexpr usize limit = 10;
    static constexpr auto lifetime = std::chrono::days(30);
    state &remote;
    hash_map<u64, std::chrono::sys_seconds> visits;
    std::mutex mutex;
    std::condition_variable_any ready;
    str parent;
    steady_clock::time_point scheduled{};
    std::stop_source batch;
    vec<str> pending;
    arr<std::jthread, 4> workers;

    static auto now() {
        return std::chrono::floor<std::chrono::seconds>(std::chrono::system_clock::now());
    }

    explicit directory_prefetch(state &owner) : remote(owner) {
        for (auto &worker : workers)
            worker = std::jthread([this](std::stop_token stop) { run(stop); });
    }

    ~directory_prefetch() {
        batch.request_stop();
        for (auto &worker : workers)
            worker.request_stop();
        for (auto &worker : workers)
            worker.join();
    }

    void schedule(const str &path, const listing &items) {
        std::lock_guard lock(mutex);
        const auto start = steady_clock::now();
        if (parent == path && start - scheduled < std::chrono::seconds(5))
            return;
        batch.request_stop();
        batch = std::stop_source{};
        pending.clear();
        parent = path;
        scheduled = start;
        const auto time = now();
        const ankerl::unordered_dense::hash<str> hash{};
        if (path != "/")
            visits[hash(path)] = time;

        // Large directories speculate only on previously visited children.
        struct candidate {
            std::chrono::sys_seconds last;
            str name;
        };
        vec<candidate> best;
        const auto prefix = path.ends_with('/') ? path : path + '/';
        usize visible{};
        for (const auto &[name, info] : items) {
            if (!info.directory || info.symlink || name.starts_with('.'))
                continue;
            auto child = prefix + name;
            if (!valid_export_path(child))
                continue;
            ++visible;
            auto it = visits.find(hash(child));
            std::chrono::sys_seconds last{};
            if (it != visits.end() && it->second > time - lifetime)
                last = it->second;
            if (visible > limit && last == std::chrono::sys_seconds{})
                continue;
            candidate next{last, std::move(child)};
            auto pos = std::ranges::lower_bound(best, next, [](const candidate &a, const candidate &b) {
                return a.last != b.last ? a.last > b.last : a.name < b.name;
            });
            best.insert(pos, std::move(next));
            if (best.size() > limit)
                best.pop_back();
        }
        for (auto it = best.rbegin(); it != best.rend(); ++it)
            if (visible <= limit || it->last != std::chrono::sys_seconds{})
                pending.push_back(std::move(it->name));
        ready.notify_all();
    }

    void run(std::stop_token stop) {
        std::unique_lock lock(mutex);
        while (ready.wait(lock, stop, [&] { return !pending.empty(); })) {
            if (stop.stop_requested())
                return;
            auto token = batch.get_token();
            auto path = std::move(pending.back());
            pending.pop_back();
            lock.unlock();
            try {
                (void)remote.load_list(path, token);
            } catch (const std::exception &) {
                // A speculative failure must not terminate the mount.
            }
            lock.lock();
        }
    }
};

mount_client::mount_client(mount_loop &loop, ssh_channel_stream &channel,
                           const str &path, bool rw, str_view scope)
    : impl(std::make_unique<state>(loop, channel)) {
    if (!valid_mount_root(path)) throw std::invalid_argument("Invalid mount root");
    impl->writable = rw;
    initialize(path, scope);
}

mount_client::mount_client(mount_loop &loop)
    : impl(loop.read_filter
        ? std::make_unique<state>(loop, pipe_stream{loop.pipes, loop.read_filter})
        : std::make_unique<state>(loop, pipe_stream{loop.pipes, pipe_input{}})) {
    initialize({}, {});
}

const str &mount_client::remote_root() const { return impl->root; }
const str &mount_client::remote_hostname() const { return impl->hostname; }
const str &mount_client::remote_home() const { return impl->home; }
bool mount_client::uses_windows_paths() const { return impl->windows_paths; }
bool mount_client::read_write() const { return impl->writable; }

int mount_client::state::exchange(std::span<request> batch, const callback &consume, session_queue::lease *owner) {
    if (failed) return -EIO;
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
    auto work = [&] {
        return std::visit([&](auto &link) {
            return link.peer.exchange(batch, receive, link.serial);
        }, transport);
    };
    if (!drive(work, over_ssh() && writable ? owner : nullptr, batch.size())) return -EIO;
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

void mount_client::state::listen() {
    auto reader = std::visit([](auto &link) { return link.peer.listen(); }, transport);
    capy::run_async(runner.context.get_executor(), reader_stop.get_token(), [this](auto) noexcept {
        failed = true;
        reader_done.release();
    })(std::move(reader));
    listening = true;
}

mount_client::state::~state() {
    prefetch.reset();
    if (listening) {
        reader_stop.request_stop();
        reader_done.acquire();
    }
}

// Only the session lease holder touches caches. The executor coalesces idle
// changes in bounded flags without acquiring the lease or waiting on callers.
bool mount_client::state::apply_changes() {
    if (failed) return false;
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
    auto [base, relative] = locate(name);
    if (!base) return {};
    auto &dirs = *watches;
    auto it = std::ranges::find(dirs, name, &subscription::name);
    if (it != dirs.end()) {
        dirs.splice(dirs.begin(), dirs, it);
        if (steady_clock::now() < it->deadline) return {};
    } else if (dirs.size() == watch_limit) {
        dirs.splice(dirs.begin(), dirs, std::prev(dirs.end()));
        dirs.front().name = name;
        dirs.front().dirty.reset();
    } else {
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
    std::visit([&](auto &link) {
        link.peer.retain(tag, [this, dirty = sub.dirty](response frame) {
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
    }, transport);
}

void mount_client::state::invalidate(str_view wire, bool include_parent) {
    ++generation;
    cache.invalidate(wire, include_parent);
    for (const auto &[file, dir] : handle_dirs) {
        if (mount_subtree(wire, dir)) {
            reads.forget(file);
            cache.forget(file);
        }
    }
    volume_expires = {};
}

mount_client::~mount_client() = default;

// Only the mount adapter translates absolute kernel names. Ordinary RPCs
// carry the most specific attachment and its relative suffix.
mount_client::state::address mount_client::state::locate(str_view path) const {
    if (!over_ssh()) return {roots.begin()->second.id, path};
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
    if (a.writable > 1 || (over_ssh() && writable != bool(a.writable)) ||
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
        if (over_ssh() && ((!windows_paths && a.platform != "unix") || !valid_resolved_root(home)))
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
    if (impl->watches) impl->listen();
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
    if (impl->over_ssh()) (void)resolve("/");
    auto guard = impl->queue.acquire();
    return !impl->failed;
}

expected<bool, int> mount_client::match_sha256(const str &path, const arr<u8, 32> &digest) {
    auto guard = impl->queue.acquire();
    auto [base, name] = impl->locate(path);
    return impl->query(msg::match{base, name, {reinterpret_cast<const char *>(digest.data()), digest.size()}},
                       [](response &r) { return r.number<u8>() == 1; });
}

// Path and handle lookups share admission, watch ordering and epoch checks.
// Only path lookups cache a missing entry.
int mount_client::state::attributes(address object, attrs &info) {
    auto [handle, path] = object;
    const bool by_path = !handle;
    auto guard = queue.acquire();
    if (!apply_changes()) return -EIO;
    const auto epoch = generation;
    opt<sfs::request> subscription;
    if (by_path) {
        subscription = watch(mount_parent(path));
        if (auto hit = writable || subscription ? nullptr : cache.find(path)) {
            if (!*hit) return -ENOENT;
            info = **hit;
            return 0;
        }
    } else {
        if (auto hit = writable ? nullptr : cache.file(handle)) {
            info = *hit;
            return 0;
        }
        if (auto it = handle_dirs.find(handle); it != handle_dirs.end())
            subscription = watch(it->second);
    }
    opt<attrs> value;
    auto [base, name] = by_path ? locate(path) : object;
    int rc = call(std::move(subscription), msg::getattr{base, name, u8(sfs::view::link)}, [&](u32, response &r) { value = describe(r); }, &guard);
    if (!writable && epoch == generation) {
        if (by_path) {
            if ((!rc && value) || rc == -ENOENT) cache.remember(path, value);
        } else if (!rc && value) cache.remember_file(handle, *value);
    }
    if (rc) return rc;
    if (!value) return by_path ? -EOPNOTSUPP : -EIO;
    info = *value;
    return 0;
}

int mount_client::stat(str_view path, attrs &info) {
    return impl->attributes({0, path}, info);
}

int mount_client::file::stat(attrs &info) {
    return handle ? impl->attributes({handle, {}}, info) : -EBADF;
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
    if (!apply_changes())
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
    auto [base, name] = locate(path);
    int rc = call(std::move(subscription), msg::readdir{base, name}, [&](u32, response &r) {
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

int mount_client::walk(str_view path, file &out) {
    if (out) return -EBUSY;
    auto guard = impl->queue.acquire();
    impl->drain_retired();
    const auto parent = mount_parent(path);
    auto subscription = impl->watch(parent);
    const auto epoch = impl->generation;
    const auto id = impl->next_fid++;
    opt<attrs> info;
    auto target = impl->locate(path);
    if (target.path.starts_with('/')) target.path.remove_prefix(1);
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
    if (!impl->writable && epoch == impl->generation) impl->cache.remember_file(id, *info);
    if (impl->watches) impl->handle_dirs.emplace(id, parent);
    out.impl = impl.get();
    out.handle = id;
    return 0;
}

int mount_client::open(str_view path, file &out, int flags, unsigned mode, attrs *opened) {
    if (!impl->writable && flags != O_RDONLY) return -EROFS;
    if (out) return -EBUSY;
    auto guard = impl->queue.acquire();
    impl->drain_retired();
    const auto parent = mount_parent(path);
    if (flags & O_TRUNC) impl->invalidate_reads();
    auto subscription = impl->watch(parent);
    const auto epoch = impl->generation;
    u32 access = flags & O_RDWR ? sfs::read | sfs::write : flags & O_WRONLY ? sfs::write : sfs::read;
    if (flags & O_CREAT) access |= sfs::create;
    if (flags & O_EXCL) access |= sfs::exclusive;
    if (flags & O_TRUNC) access |= sfs::truncate;
    if (flags & O_APPEND) access |= sfs::append;
    const auto id = impl->next_fid++;
    opt<attrs> info;
    const bool preload = !impl->writable || (impl->leases && access == sfs::read);
    const auto expiry = steady_clock::now() + read_lease;
    if (preload) access |= sfs::prefetch;
    auto target = impl->locate(path);
    // TODO(tag admission): let independent read-only OPENATs overlap after
    // detaching WATCH and pending_close from shared state. Publish cache results
    // under the lease only if the attachment and generation are still current.
    msg::openat req{target.base, id, access, mode, target.path, preload ? impl->pending_close : 0};
    if (preload) impl->pending_close = 0;
    int rc = impl->call(std::move(subscription), std::move(req), [&](u32, response &r) {
        info = describe(r);
        const auto version = impl->leases ? r.number<u64>() : 0;
        if (preload && !r.body.empty()) {
            if (!info || r.body.size() != info->filesize || r.body.size() > sfs::inline_limit)
                throw std::runtime_error("invalid inline file");
            if (impl->leases) {
                if (impl->accept_grant(version) && steady_clock::now() < expiry)
                    impl->reads.publish(id, 0, vec<char>(r.body.begin(), r.body.end()), 0, expiry);
            } else if (epoch == impl->generation) {
                impl->reads.remember(id, 0, r.body);
                impl->inline_file = id;
            }
            r.body = {};
        }
    });
    if (rc) return rc;
    if (!info || info->directory) {
        impl->call(msg::clunk{id});
        return info ? -EISDIR : -EOPNOTSUPP;
    }
    if (!impl->writable && epoch == impl->generation) impl->cache.remember_file(id, *info);
    if (impl->watches) impl->handle_dirs.emplace(id, parent);
    if (opened) *opened = *info;
    out.impl = impl.get();
    out.handle = id;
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

int mount_client::mkdir(const char *path, unsigned mode) {
    if (!impl->writable) return -EROFS;
    auto guard = impl->queue.acquire();
    auto [base, name] = impl->locate(path);
    return impl->call(msg::mkdir{base, name, mode}, [](u32, response &r) { r.attributes(); });
}

int mount_client::remove(const char *path, bool directory) {
    if (!impl->writable) return -EROFS;
    auto guard = impl->queue.acquire();
    auto [base, name] = impl->locate(path);
    return impl->call(msg::unlinkat{base, name, u8(directory)});
}

int mount_client::rename(const char *from, const char *to, bool replace) {
    if (!impl->writable) return -EROFS;
    auto guard = impl->queue.acquire();
    auto src = impl->locate(from);
    auto dst = impl->locate(to);
    return impl->call(msg::renameat{src.base, src.path, dst.base, dst.path, u8(replace)});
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
    auto target = object.base ? object : locate(object.path);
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
    : impl(other.impl), handle(std::exchange(other.handle, 0)) {}

mount_client::file::~file() {
    if (!handle) return;
    // Never wait for session admission or network I/O during unwinding.
    std::lock_guard lock(impl->retired_mutex);
    impl->retired.push_back(handle);
}

int mount_client::file::close() {
    if (!handle) return 0;
    auto guard = impl->queue.acquire();
    const auto id = std::exchange(handle, 0);
    return impl->release(id) ? impl->call(msg::clunk{id}) : 0;
}

// Drain before allocating another fid. Disconnect releases any remaining fids.
void mount_client::state::drain_retired() {
    vec<file_id> files;
    {
        std::lock_guard lock(retired_mutex);
        files.swap(retired);
    }
    if (files.empty()) return;
    const auto limit = over_ssh() ? sfs::window : 8u;
    transfers.clear();
    auto flush = [&] {
        exchange(transfers, [](u32, response &r) { (void)status(r); });
        transfers.clear();
    };
    for (auto id : files) {
        if (release(id)) transfers.emplace_back(msg::clunk{id});
        if (transfers.size() == limit) flush();
    }
    if (!transfers.empty()) flush();
}

// Return whether a standalone CLUNK is needed. Inline reads piggyback on OPENAT.
bool mount_client::state::release(file_id handle) {
    handle_dirs.erase(handle);
    cache.forget(handle);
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
    auto limit = over_ssh() ? sfs::window : 8u;
    data = data.first(std::min(data.size(), queue.budget(op)));
    vec<sfs::request> local;
    auto &batch = owner && over_ssh() && writable ? local : transfers;
    batch.clear();
    batch.reserve(std::clamp<usize>((data.size() + transfer_block - 1) / transfer_block, 8, limit));
    if constexpr (!writing) {
        if (auto it = handle_dirs.find(file); it != handle_dirs.end())
            if (auto sub = watch(it->second)) batch.push_back(std::move(*sub));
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
    // TODO(tag admission): refill READs as individual tags finish. Keep offsets
    // stable across refills and drain speculative replies after EOF or failure.
    // Only the contiguous prefix may reach the caller or the read cache.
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
        impl->queue.yield(guard, size > 4096);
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
