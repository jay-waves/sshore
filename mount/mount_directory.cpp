#include "mount_session.hpp"
#include <boost/capy/ex/run_async.hpp>

namespace ssho {
using namespace mount_detail;

mount_client::state::background_work::~background_work() {
    directories.cancel();
    pool.join();
}

void mount_client::state::background_work::schedule(const str &path, const listing &items) {
    std::unique_lock lock(mutex);
    directories.schedule(path, items);
    // Reserve consumers before dispatch. Capy may run them inline on a pool thread.
    const auto count = std::min(concurrency - active, unsigned(directories.size()));
    active += count;
    lock.unlock();
    for (unsigned i = 0; i < count; ++i) {
        try {
            capy::run_async(pool.get_executor())(drain());
        } catch (const std::exception &) {
            lock.lock();
            active -= count - i;
            return; // Prefetch admission must not fail a foreground listing.
        }
    }
}

task<void> mount_client::state::background_work::drain() {
    std::unique_lock lock(mutex);
    while (!directories.empty()) {
        auto [path, token] = directories.take();
        if (token.stop_requested()) break;
        lock.unlock();
        try {
            // load_list still waits for RPC completion. Keep it off the reactor.
            (void)remote.load_list(path, token);
        } catch (const std::exception &) {
            // A speculative failure must not terminate the mount.
        }
        lock.lock();
    }
    --active;
    co_return;
}

void mount_client::start_prefetch() {
    impl->background = std::make_unique<state::background_work>(*impl);
}

void mount_client::stop_prefetch() {
    impl->background.reset();
}

mount_client::list_result mount_client::list(const str &path) {
    return impl->load_list(path);
}

mount_client::list_result mount_client::opendir(const str &path, file &out) {
    attrs info{};
    int rc = walk(path, out, &info);
    if (rc == -EOPNOTSUPP) return list(path); // Virtual grant ancestor.
    if (rc) return std::unexpected(rc);
    auto items = info.directory ? out.list() : list_result(std::unexpected(-ENOTDIR));
    if (!items) out.close();
    return items;
}

mount_client::list_result mount_client::file::list() {
    if (!handle) return std::unexpected(-EBADF);
    return impl->load_list({*this, {}});
}

mount_client::list_result mount_client::state::load_list(name entry, std::stop_token stop) {
    const bool speculative = stop.stop_possible();
    auto guard = queue.acquire(speculative);
    if (stop.stop_requested()) return std::unexpected(-ECANCELED);
    if (!apply_changes()) return std::unexpected(-EIO);

    const address target{entry.dir ? entry.dir->handle : 0, entry.path};
    const str_view hint = entry.dir ? str_view(entry.dir->watch_path) : entry.path;
    const auto ref = reference(entry, route(target));
    const auto key = cache.resolve(ref);
    auto subscription = watches.prepare(hint);
    const auto epoch = cache.generation;
    directory_snapshot items;
    if (key && !subscription) items = cache.list(*key, steady_clock::now(), !speculative);
    if (!items) {
        auto listing_data = std::make_shared<listing>();
        if (int rc = read_directory(guard, target, listing_data.get(), stop, std::move(subscription)))
            return std::unexpected(rc);
        items = std::move(listing_data);
        if (epoch != cache.generation || !key) return items;
        const auto now = steady_clock::now();
        guard.unlock();
        auto index = std::make_unique<mount_cache::directory_index>(items, now, epoch);
        guard.lock();
        if (epoch != cache.generation || stop.stop_requested()) return items;
        cache.remember_list(*key, std::move(index), speculative);
    }
    if (!speculative && !hint.empty() && background) {
        str path(hint);
        guard.unlock();
        background->schedule(path, *items);
    }
    return items;
}

int mount_client::check_empty(const str &path) {
    auto guard = impl->queue.acquire();
    return impl->read_directory(guard, {0, path}, nullptr, {}, {});
}

int mount_client::file::check_empty() {
    if (!handle) return -EBADF;
    auto guard = impl->queue.acquire();
    return impl->read_directory(guard, {handle, {}}, nullptr, {}, {});
}

bool mount_client::state::read_entries(response &r, listing *items, std::stop_token stop) {
    bool found{};
    for (auto n = r.number(); n; --n) {
        auto child = r.string();
        auto info = describe(r);
        if (child.empty() || child == "." || child == ".." || child.contains('/') || child.contains('\0'))
            continue;
        found = true;
        if (!items || !info || stop.stop_requested()) continue;
        items->push_back({str(child), *info});
    }
    return found;
}

int mount_client::state::read_directory(session_queue::lease &guard, address target, listing *items, std::stop_token stop,
                                 opt<request> subscription) {
    bool found{};
    auto [base, name] = route(target);
    int rc = call(std::move(subscription), msg::readdir{base, name}, [&](u32, response &r) {
        found |= read_entries(r, items, stop);
    }, &guard);
    if (rc) return rc;
    if (stop.stop_requested()) return -ECANCELED;
    return !items && found ? -ENOTEMPTY : 0;
}

int mount_client::walk(name entry, file &out, attrs *walked) {
    if (out) return -EBUSY;
    auto guard = impl->queue.acquire();
    auto resolved = impl->resolve_name(entry);
    if (!resolved) return resolved.error();
    auto [base, path] = *resolved;
    const auto ref = impl->reference(entry, *resolved);
    if (!base || (!entry.dir && impl->mounts.windows_paths && path.empty() && entry.path == "/"))
        return -EOPNOTSUPP;
    if (!entry.dir && path.starts_with('/')) path.remove_prefix(1);
    const auto id = impl->next_fid++;
    const auto parent = entry.dir ? str_view{} : mount_parent(entry.path);
    auto subscription = impl->watches.prepare(parent);
    const auto epoch = impl->cache.generation;
    opt<attrs> info;
    bool partial{};
    vec<qid> steps;
    auto decode = [&](u32, response &r) {
        const auto count = r.number();
        if (count > 256) throw std::runtime_error("invalid walk length");
        steps.reserve(count);
        for (u32 i = 0; i < count; ++i) steps.push_back(r.read<qid>());
        partial = r.body.empty();
        if (!partial) info = describe(r);
        if (count && info && steps.back() != info->id) throw std::runtime_error("inconsistent walk identity");
    };
    int rc = impl->call(std::move(subscription), msg::walk{base, id, path}, decode, &guard);
    if (rc) return rc;
    if (epoch == impl->cache.generation) impl->cache.walk(ref, steps);
    if (partial) return -ENOENT;
    if (!info) {
        impl->call(msg::clunk{id}, {}, &guard);
        return -EOPNOTSUPP;
    }
    const auto scope = entry.dir ? entry.dir->scope : base;
    if (epoch != impl->cache.generation && !impl->mounts.has_scope(scope)) return -ENOENT;
    impl->bind_file(out, id, scope, entry, *info);
    if (epoch == impl->cache.generation) impl->cache.remember(out.key(), *info);
    if (walked) *walked = *info;
    return 0;
}
} // namespace ssho
