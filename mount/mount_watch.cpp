#include "mount_watch.hpp"
#include "mount_protocol.hpp"
#include <libssh/sftp.h>
#include <algorithm>
#include <cstdio>
#ifdef _WIN32
#include <windows.h>
#include <io.h>
#else
#include <poll.h>
#include <unistd.h>
#endif

namespace ssho {
namespace {
using namespace std::chrono_literals;
using clock_type = std::chrono::steady_clock;

int available(sftp_session session) {
    if (session->channel)
        return ssh_channel_poll(session->channel, 0);
#ifdef _WIN32
    DWORD bytes{};
    if (!PeekNamedPipe(reinterpret_cast<HANDLE>(_get_osfhandle(_fileno(stdin))),
                       nullptr, 0, nullptr, &bytes, nullptr))
        return -1;
    return bytes != 0;
#else
    pollfd input{STDIN_FILENO, POLLIN, 0};
    int rc;
    do {
        rc = poll(&input, 1, 0);
    } while (rc < 0 && errno == EINTR);
    return rc;
#endif
}
} // namespace

void sftp_mount::offer_events() {
    sftp->ssho_markers = 1;
    if (writable)
        return;
    watches = std::make_unique<subscriptions>();
    sftp->ssho_owner = this;
    sftp->ssho_change = [](void *owner, const char *data, u32 size) noexcept {
        auto &self = *static_cast<sftp_mount *>(owner);
        str_view dir = size ? str_view(data, size) : str_view{};
        if (!dir.empty() && !valid_export_path(dir))
            return -1;
        ++self.stats.changes;
        if (dir.empty()) {
            ++self.stats.resets;
            for (auto &sub : self.watches->dirs) {
                sub.confirmed = false;
                if (!sub.pending)
                    sub.deadline = {};
            }
        }
        self.invalidate(dir);
        return 0;
    };
    sftp->ssho_watch_ack = [](void *owner, void *token, u32 status) noexcept {
        auto &self = *static_cast<sftp_mount *>(owner);
        auto &sub = *static_cast<subscriptions::subscription *>(token);
        sub.pending = false;
        sub.confirmed = status == SSH_FX_OK;
        sub.deadline = clock_type::now() + (sub.confirmed ? 30s : 1s);
        if (sub.confirmed) {
            ++self.stats.watch_acks;
        } else {
            ++self.stats.watch_errors;
            self.invalidate(sub.name);
        }
    };
}

// All entry points run under the session lease, including libssh callbacks.
// Do not start a second reader or wait for a watch acknowledgement here.
bool sftp_mount::poll_events() {
    if (sftp->write_failed)
        return false;
    if (!sftp->ssho_change || watches->dirs.empty())
        return true;
    for (usize n = 0; n < 2 * watch_limit; ++n) {
        int ready = available(sftp.get());
        if (!ready)
            return true;
        if (ready < 0 || sftp_read_and_dispatch(sftp.get()) != SSH_OK) {
            invalidate({});
            return false;
        }
    }
    // Never return cached data behind a backlog of unread changes.
    invalidate({});
    return true;
}

void sftp_mount::watch(const str &path, bool directory) {
    if (!sftp->ssho_change || watches->disabled)
        return;
    const auto name = directory ? str_view(path) : mount_parent(path);
    if (!valid_export_path(name))
        return;
    auto &dirs = watches->dirs;
    const auto now = clock_type::now();
    auto it = std::ranges::find(dirs, name, &subscriptions::subscription::name);
    str remove;
    if (it != dirs.end()) {
        dirs.splice(dirs.begin(), dirs, it);
        if (now < it->deadline)
            return;
        if (it->pending) {
            watches->disabled = true;
            invalidate({});
            return;
        }
    } else {
        if (dirs.size() == watch_limit) {
            auto old = std::ranges::find_if(dirs.rbegin(), dirs.rend(),
                                             [](const auto &sub) { return !sub.pending; });
            if (old == dirs.rend())
                return;
            remove = std::move(old->name);
            dirs.erase(std::prev(old.base()));
        }
        dirs.push_front({str(name)});
        it = dirs.begin();
    }
    // Subscribing to a child does not signal a change in the parent listing.
    if (!it->confirmed)
        invalidate(it->name, false);
    it->deadline = now + 3s;
    // Splicing preserves node addresses. Pending nodes stay pinned until STATUS.
    it->pending = ssho_watch_begin(sftp.get(), it->name.c_str(), remove.c_str(), &*it) == SSH_OK;
    if (!it->pending) {
        watches->disabled = true;
        invalidate({});
    }
}

void sftp_mount::invalidate(str_view wire, bool include_parent) {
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
