#include "mount_session.hpp"

namespace ssho {
using namespace mount_detail;

mount_client::state::background_work::background_work(state &owner) : remote(owner), workers(owner.mounts.writable ? 1 : 4) {
    for (auto &worker : workers)
        worker = std::jthread([this](std::stop_token stop) { run(stop); });
}

mount_client::state::background_work::~background_work() {
    directories.cancel();
    for (auto &worker : workers)
        worker.request_stop();
    for (auto &worker : workers)
        worker.join();
}

void mount_client::state::background_work::run(std::stop_token stop) {
    std::unique_lock lock(remote.fids.mutex);
    while (remote.fids.ready.wait(lock, stop, [&] { return !remote.fids.retired.empty() || !directories.empty(); })) {
        if (stop.stop_requested())
            return;
        if (!remote.fids.retired.empty()) {
            lock.unlock();
            {
                auto guard = remote.queue.acquire();
                remote.drain_retired(guard);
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
void mount_client::start_prefetch() {
    impl->background = std::make_unique<state::background_work>(*impl);
}

void mount_client::stop_prefetch() {
    impl->background.reset();
}

mount_client::list_result mount_client::list(const str &path) {
    return impl->load_list({0, path});
}

mount_client::list_result mount_client::opendir(const str &path, file &out) {
    if (out) return std::unexpected(-EBUSY);
    if (!impl->mounts.writable) return list(path);
    auto items = std::make_shared<listing>();
    int rc = impl->walk(path, out, nullptr, items.get());
    if (rc == -EOPNOTSUPP) return list(path);
    if (rc) return std::unexpected(rc);
    return items;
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
    if (auto it = cache.watched_files.find(target.base); it != cache.watched_files.end()) {
        hint = it->second.watch_path;
        key = it->second.key;
    }
    auto subscription = watches.prepare(hint);
    const auto epoch = cache.generation;
    const bool cacheable = !mounts.writable && !hint.empty();
    directory_snapshot items;
    if (cacheable && !subscription)
        items = cache.metadata.list(hint, steady_clock::now(), !speculative, key);
    if (!items) {
        auto listing_data = std::make_shared<listing>();
        if (int rc = read_directory(guard, target, listing_data.get(), stop, std::move(subscription)))
            return std::unexpected(rc);
        items = std::move(listing_data);
        if (cacheable && epoch == cache.generation && !stop.stop_requested())
            cache.metadata.remember_list(hint, items, steady_clock::now(), speculative, key);
    }
    if (cacheable && !speculative && background) {
        str path(hint);
        guard.unlock();
        std::lock_guard lock(fids.mutex);
        background->directories.schedule(path, *items);
        fids.ready.notify_all();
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
    const auto epoch = cache.generation;
    str prefix;
    if (!target.base && !mounts.writable && !stop.stop_possible()) {
        prefix = target.path;
        if (!prefix.ends_with('/')) prefix += '/';
    }
    bool found{};
    auto [base, name] = route(target);
    int rc = call(std::move(subscription), msg::readdir{base, name}, [&](u32, response &r) {
        found |= read_entries(r, items, stop);
    }, &guard);
    if (!rc && items && !prefix.empty() && epoch == cache.generation)
        for (const auto &item : *items) cache.metadata.remember(prefix + item.name, item.info);
    if (rc) return rc;
    if (stop.stop_requested()) return -ECANCELED;
    return !items && found ? -ENOTEMPTY : 0;
}

int mount_client::walk(name entry, file &out, attrs *walked) {
    return impl->walk(entry, out, walked, nullptr);
}

int mount_client::state::walk(name entry, file &out, attrs *walked, listing *items) {
    if (out) return -EBUSY;
    auto guard = queue.acquire();
    auto resolved = resolve_name(entry);
    if (!resolved) return resolved.error();
    auto [base, path] = *resolved;
    if (!base || (!entry.dir && mounts.windows_paths && path.empty() && entry.path == "/"))
        return -EOPNOTSUPP;
    if (!entry.dir && path.starts_with('/')) path.remove_prefix(1);
    drain_retired(guard);
    const auto id = fids.next++;
    const auto parent = entry.dir ? str_view{} : mount_parent(entry.path);
    auto subscription = watches.prepare(parent);
    const auto epoch = cache.generation;
    opt<attrs> info;
    bool partial{};
    auto decode = [&](u32, response &r) {
        const auto count = r.number();
        if (count > 256) throw std::runtime_error("invalid walk length");
        for (u32 i = 0; i < count; ++i) r.read<qid>();
        partial = r.body.empty();
        if (!partial) info = describe(r);
    };
    request walk_request = msg::walk{base, id, path};
    int rc{}, list_error{};
    if (items) {
        // Writable FUSE opens have no WATCH. Pipeline the dependent listing on the new fid.
        arr batch{std::move(walk_request), request(msg::readdir{id, {}})};
        int error = exchange(batch, [&](u32 i, response &r) {
            if (r.kind == sfs::result::status) (i ? list_error : rc) = status(r);
            else if (i) read_entries(r, items, {});
            else decode(i, r);
        }, &guard);
        if (error) return error;
    } else {
        rc = call(std::move(subscription), std::move(walk_request), decode, &guard);
    }
    if (rc || partial) return rc ? rc : -ENOENT;
    if (!info || (items && !info->directory) || list_error) {
        call(msg::clunk{id}, {}, &guard);
        if (!info) return -EOPNOTSUPP;
        return info->directory ? list_error : -ENOTDIR;
    }
    const auto scope = entry.dir ? entry.dir->scope : base;
    if (epoch != cache.generation && !mounts.has_scope(scope)) return -ENOENT;
    const auto hint = info->directory && !entry.dir ? entry.path : parent;
    bind_file(out, id, scope, hint, *info, epoch);
    if (walked) *walked = *info;
    return 0;
}
} // namespace ssho
