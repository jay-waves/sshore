#include "mount_session.hpp"

namespace ssho {
using namespace mount_detail;

int mount_client::state::exchange(std::span<request> batch, const callback &consume, session_queue::lease *owner) {
    const bool opening = batch.front().code() == op::watch;
    // Renewals and LRU eviction flush the previous tag in the same write
    // batch, before installing the new watch and issuing its dependent RPC.
    std::pmr::vector<request> renewed{capy::get_recycling_memory_resource()};
    if (opening && watches.previous()) {
        renewed.reserve(batch.size() + 1);
        renewed.emplace_back(msg::flush{watches.previous()});
        for (auto &item : batch) renewed.push_back(std::move(item));
        batch = renewed;
    }
    opt<subscriptions::opening> pending;
    if (opening) pending.emplace(watches.begin());
    auto receive = [&](u32 i, response r) {
        if (batch[i].code() == op::flush) {
            if (status(r)) throw std::runtime_error("failed to flush subscription");
        } else if (batch[i].code() == op::watch) {
            watches.acknowledge(*pending, rpc, batch[i].tag(), r);
        } else {
            consume(i - opening - !renewed.empty(), r);
        }
        r.finish();
    };
    // The read budget bounds outstanding blocks, not the number of replies
    // that must complete together. Leave one global tag for foreground work.
    // FLUSH and WATCH may precede the data requests.
    const auto depth = batch.back().code() == op::read
        ? std::clamp<usize>(queue.budget(session_queue::direction::read) / transfer_block, 1, sfs::window - 1)
        : sfs::window;
    auto complete = [&] {
        if (owner) owner->lock();
        if (pending) watches.finish(*pending);
    };
    if (owner) owner->unlock();
    bool ok;
    try {
        ok = rpc.exchange_blocking(batch, receive, depth);
    } catch (...) {
        complete();
        throw;
    }
    complete();
    return ok && apply_changes() ? 0 : -EIO;
}

int mount_client::state::call(request req, const callback &consume, session_queue::lease *owner) {
    return call({}, std::move(req), consume, owner);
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

void subscriptions::invalidate() {
    for (auto &sub : dirs) sub.deadline = {};
    cache.invalidate();
}

void subscriptions::apply() {
    if (!mounts.notifications || !changed.exchange(false)) return;
    if (reset.exchange(false)) return invalidate();
    for (auto &sub : dirs)
        if (sub.dirty && sub.dirty->exchange(false)) cache.notified(mounts.reference(mounts.locate(sub.name)));
}

opt<request> subscriptions::prepare(str_view name) {
    if (!mounts.notifications || !valid_export_path(name)) return {};
    auto it = std::ranges::find(dirs, name, &entry::name);
    if (it != dirs.end()) {
        dirs.splice(dirs.begin(), dirs, it);
        if (it->pending || steady_clock::now() < it->deadline) return {};
    }
    auto [base, relative] = mounts.locate(name);
    if (!base) return {};
    if (it == dirs.end()) {
        if (dirs.size() == watch_limit) {
            auto victim = std::ranges::find(dirs.rbegin(), dirs.rend(), false, &entry::pending);
            if (victim == dirs.rend()) return {};
            dirs.splice(dirs.begin(), dirs, std::prev(victim.base()));
            dirs.front().name = name;
            dirs.front().dirty.reset();
        } else dirs.push_front({str(name)});
    }
    // Installing a watch does not change a binding or extend its lease.
    // A failed subscription or a change during setup invalidates it in finish().
    return request(msg::watch{base, relative});
}

subscriptions::opening subscriptions::begin() {
    auto &sub = dirs.front();
    sub.pending = true;
    sub.deadline = steady_clock::time_point::max();
    return {sub};
}

void subscriptions::acknowledge(opening &pending, mount_loop::rpc &rpc, u32 tag, response &r) {
    if (r.kind == sfs::result::status) {
        if (!status(r)) throw std::runtime_error("missing subscription tag");
        return;
    }
    auto dirty = std::make_shared<std::atomic_bool>(false);
    rpc.retain(tag, [this, dirty](response frame) {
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
    pending.dirty = std::move(dirty);
    pending.tag = tag;
}

void subscriptions::finish(opening &pending) {
    auto &sub = pending.target;
    sub.pending = false;
    sub.tag = pending.tag;
    sub.dirty = std::move(pending.dirty);
    if (sub.deadline != steady_clock::time_point{})
        sub.deadline = steady_clock::now() + (sub.tag ? 30s : 1s);
    if (!sub.tag || sub.dirty->exchange(false)) cache.notified(mounts.reference(mounts.locate(sub.name)));
}
} // namespace ssho
