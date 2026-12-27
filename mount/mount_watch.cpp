#include "mount_watch.hpp"
#include "fs_rpc_client.hpp"
#include <algorithm>

namespace ssho {
using namespace std::chrono_literals;

void mount_client::changed(str_view dir) {
    if (!watches) throw std::runtime_error("unexpected mount notification");
    ++stats.changes;
    if (dir.empty()) {
        ++stats.resets;
        for (auto &sub : watches->dirs) {
            sub.confirmed = false;
            sub.deadline = {};
        }
    }
    invalidate(dir);
}

opt<rpc::request> mount_client::watch(str_view name) {
    if (!watches || !valid_export_path(name)) return {};
    auto &dirs = watches->dirs;
    auto it = std::ranges::find(dirs, name, &subscriptions::subscription::name);
    str remove;
    if (it != dirs.end()) {
        dirs.splice(dirs.begin(), dirs, it);
        if (steady_clock::now() < it->deadline) return {};
    } else {
        if (dirs.size() == watch_limit) {
            remove = std::move(dirs.back().name);
            dirs.pop_back();
        }
        dirs.push_front({str(name)});
    }
    auto &sub = dirs.front();
    if (!sub.confirmed) invalidate(sub.name, false);
    rpc::request req(rpc::op::watch);
    req.string(sub.name).string(remove);
    return req;
}

// A session lease pins the most recently selected directory through the batch.
void mount_client::watched(bool ok) {
    auto &sub = watches->dirs.front();
    sub.confirmed = ok;
    sub.deadline = steady_clock::now() + (sub.confirmed ? 30s : 1s);
    if (sub.confirmed) ++stats.watch_acks;
    else {
        ++stats.watch_errors;
        invalidate(sub.name);
    }
}

void mount_client::invalidate(str_view wire, bool include_parent) {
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
} // namespace ssho
