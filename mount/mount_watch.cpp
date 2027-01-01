#include "mount_state.hpp"
#include <algorithm>

namespace ssho {
using namespace std::chrono_literals;

void mount_client::state::changed(str_view dir) {
    if (!watches) throw std::runtime_error("unexpected mount notification");
    if (dir.empty()) {
        for (auto &sub : *watches) {
            sub.confirmed = false;
            sub.deadline = {};
        }
    }
    invalidate(dir);
}

opt<sfs::request> mount_client::state::watch(str_view name) {
    if (!watches || !valid_export_path(name)) return {};
    auto &dirs = *watches;
    auto it = std::ranges::find(dirs, name, &subscription::name);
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
    return sfs::request(sfs::msg::watch{sub.name, remove});
}

// A session lease pins the most recently selected directory through the batch.
void mount_client::state::watched(bool ok) {
    auto &sub = watches->front();
    sub.confirmed = ok;
    sub.deadline = steady_clock::now() + (sub.confirmed ? 30s : 1s);
    if (!sub.confirmed) {
        invalidate(sub.name);
    }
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
} // namespace ssho
