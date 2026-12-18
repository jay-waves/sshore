#include "mount_watch.hpp"
#include "mount_events.hpp"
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

extern "C" int ssho_watch_begin(sftp_session, const char *, const char *, uint32_t *);
extern "C" int ssho_dispatch_one(sftp_session);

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
        if (!dir.empty() && !valid_watch_path(dir))
            return -1;
        if (dir.empty()) {
            for (auto &sub : self.watches->dirs) {
                sub.confirmed = false;
                if (!sub.pending)
                    sub.deadline = {};
            }
        }
        self.invalidate(dir);
        return 0;
    };
    sftp->ssho_watch_ack = [](void *owner, u32 id, u32 status) noexcept {
        auto &self = *static_cast<sftp_mount *>(owner);
        auto &dirs = self.watches->dirs;
        if (!id)
            return 0;
        auto it = std::ranges::find(dirs, id, &subscriptions::subscription::pending);
        if (it == dirs.end())
            return 0;
        it->pending = 0;
        it->confirmed = status == SSH_FX_OK;
        it->deadline = clock_type::now() + (it->confirmed ? 30s : 1s);
        if (!it->confirmed)
            self.invalidate(it->name);
        return 1;
    };
}

// All entry points run under the session lease, including libssh callbacks.
// Do not start a second reader or wait for a watch acknowledgement here.
bool sftp_mount::poll_events() {
    if (!sftp->ssho_change || watches->dirs.empty())
        return true;
    for (usize n = 0; n < 2 * watch_limit; ++n) {
        int ready = available(sftp.get());
        if (!ready)
            return true;
        if (ready < 0 || ssho_dispatch_one(sftp.get()) != SSH_OK) {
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
    auto parent = directory ? str_view(path) : mount_parent(path);
    auto name = root;
    if (parent != "/" || name.empty())
        name += parent;
    if (!valid_watch_path(name))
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
        dirs.push_front({std::move(name), 0, {}});
        it = dirs.begin();
    }
    if (!it->confirmed)
        invalidate(it->name);
    it->deadline = now + 3s;
    if (ssho_watch_begin(sftp.get(), it->name.c_str(), remove.c_str(), &it->pending) != SSH_OK) {
        watches->disabled = true;
        invalidate({});
    }
}

void sftp_mount::invalidate(str_view wire) {
    if (!wire.empty()) {
        if (!wire.starts_with(root))
            return;
        wire.remove_prefix(root.size());
        if (wire.empty())
            wire = "/";
        else if (!wire.starts_with('/'))
            return;
    }
    ++generation;
    cache.invalidate(wire);
    for (const auto &[file, dir] : handle_dirs) {
        if (wire.empty() || dir == wire) {
            reads.forget(file);
            cache.forget(file);
        }
    }
    volume_expires = {};
}
} // namespace ssho
