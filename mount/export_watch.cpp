#include "export_watch.hpp"
#include "mount_protocol.hpp"
#include <ios>

#include <algorithm>
#include <condition_variable>
#include <mutex>
#include <thread>
#ifndef _WIN32
#include <sys/inotify.h>
#endif

namespace ssho::export_fs {
namespace {
using namespace std::chrono_literals;


struct changes {
    bool reset{};
    vec<str> paths;

    void add(const str &name) {
        if (!reset && std::ranges::find(paths, name) == paths.end())
            paths.push_back(name);
    }
};

#ifdef _WIN32
// Each directory has one outstanding read. Keep the OVERLAPPED and its buffer
// at stable addresses until cancellation has completed.
class subscription {
    box<void, decltype([](HANDLE h) { CloseHandle(h); })> handle;
    OVERLAPPED pending{};
    alignas(DWORD) arr<std::byte, 16384> buffer;

    bool arm() {
        pending = {};
        constexpr DWORD filter = FILE_NOTIFY_CHANGE_FILE_NAME | FILE_NOTIFY_CHANGE_DIR_NAME |
            FILE_NOTIFY_CHANGE_ATTRIBUTES | FILE_NOTIFY_CHANGE_SIZE | FILE_NOTIFY_CHANGE_LAST_WRITE;
        return ReadDirectoryChangesW(handle.get(), buffer.data(), DWORD(buffer.size()), FALSE,
                                     filter, nullptr, &pending, nullptr) != FALSE;
    }
public:
    explicit subscription(const directory &dir) {
        auto h = ReOpenFile(dir.native_handle().h, FILE_LIST_DIRECTORY,
                            FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE,
                            FILE_FLAG_BACKUP_SEMANTICS | FILE_FLAG_OVERLAPPED);
        if (h == INVALID_HANDLE_VALUE)
            throw std::system_error(GetLastError(), std::system_category());
        handle.reset(h);
        if (!arm())
            throw std::system_error(GetLastError(), std::system_category());
    }
    ~subscription() {
        CancelIoEx(handle.get(), &pending);
        DWORD ignored{};
        GetOverlappedResult(handle.get(), &pending, &ignored, TRUE);
    }
    bool collect(const str &name, changes &batch) {
        DWORD size{};
        if (!GetOverlappedResult(handle.get(), &pending, &size, FALSE))
            return GetLastError() == ERROR_IO_INCOMPLETE;
        if (!size)
            batch.reset = true;
        for (DWORD offset = 0; offset < size;) {
            const auto &event = *reinterpret_cast<const FILE_NOTIFY_INFORMATION *>(buffer.data() + offset);
            if (event.Action == FILE_ACTION_REMOVED || event.Action == FILE_ACTION_RENAMED_OLD_NAME)
                batch.reset = true;
            if (!event.NextEntryOffset)
                break;
            offset += event.NextEntryOffset;
        }
        batch.add(name);
        return arm();
    }
};
#else
struct inotify_source {
    int fd = inotify_init1(IN_NONBLOCK | IN_CLOEXEC);
    inotify_source() {
        if (fd < 0)
            throw std::system_error(errno, std::generic_category());
    }
    inotify_source(const inotify_source &) = delete;
    ~inotify_source() { close(fd); }
};
#endif
} // namespace

struct directory_watches::state {
    std::mutex mutex;
    std::condition_variable_any wake;
#ifdef _WIN32
    hash_map<str, box<subscription>> watches;
#else
    inotify_source source;
    hash_map<int, str> watches;
#endif
    notify send;
    std::jthread reader;

    explicit state(notify fn) : send(fn), reader([this](std::stop_token stop) { run(stop); }) {}

    void replace(directory dir, str name, str_view remove) {
        std::lock_guard lock(mutex);
#ifdef _WIN32
        if (!remove.empty())
            watches.erase(str(remove));
        if (watches.size() >= watch_limit && !watches.contains(name))
            throw std::system_error(std::make_error_code(std::errc::no_buffer_space));
        watches.insert_or_assign(name, std::make_unique<subscription>(dir));
#else
        for (auto it = watches.begin(); it != watches.end();) {
            if (it->second == remove || it->second == name) {
                inotify_rm_watch(source.fd, it->first);
                it = watches.erase(it);
            } else {
                ++it;
            }
        }
        if (watches.size() >= watch_limit)
            throw std::system_error(std::make_error_code(std::errc::no_buffer_space));
        // Resolve through the already confined handle, never the untrusted path.
        auto pinned = "/proc/self/fd/" + std::to_string(dir.native_handle().fd);
        constexpr u32 mask = IN_CREATE | IN_DELETE | IN_MODIFY | IN_ATTRIB | IN_MOVE |
                             IN_MOVE_SELF | IN_DELETE_SELF | IN_ONLYDIR;
        int id = inotify_add_watch(source.fd, pinned.c_str(), mask);
        if (id < 0)
            throw std::system_error(errno, std::generic_category());
        watches.insert_or_assign(id, std::move(name));
#endif
        wake.notify_one();
    }

    changes collect() {
        changes batch;
#ifdef _WIN32
        std::erase_if(watches, [&](const auto &entry) {
            if (entry.second->collect(entry.first, batch))
                return false;
            batch.reset = true;
            return true;
        });
#else
        alignas(inotify_event) arr<char, 32768> buf;
        // Bound drain time under sustained churn so subscriptions still make progress.
        for (int pass = 0; pass < 16; ++pass) {
            const auto size = read(source.fd, buf.data(), buf.size());
            if (size < 0) {
                if (errno != EAGAIN && errno != EINTR)
                    batch.reset = true;
                break;
            }
            for (isize pos = 0; pos < size;) {
                const auto &event = *reinterpret_cast<const inotify_event *>(buf.data() + pos);
                pos += sizeof(event) + event.len;
                if (event.mask & IN_Q_OVERFLOW)
                    batch.reset = true;
                auto it = watches.find(event.wd);
                if (it == watches.end())
                    continue;
                if (event.mask & (IN_DELETE | IN_MOVED_FROM | IN_MOVE_SELF | IN_DELETE_SELF | IN_IGNORED))
                    batch.reset = true;
                if (event.mask & IN_IGNORED)
                    watches.erase(it);
                else
                    batch.add(it->second);
            }
        }
#endif
        return batch;
    }

    void run(std::stop_token stop) {
        std::unique_lock lock(mutex);
        while (!stop.stop_requested()) {
            if (!wake.wait(lock, stop, [&] { return !watches.empty(); }))
                break;
            wake.wait_for(lock, stop, 50ms, [] { return false; });
            if (stop.stop_requested())
                break;
            auto batch = collect();
            lock.unlock();
            try {
                if (batch.reset)
                    send({});
                else
                    for (const auto &dir : batch.paths)
                        send(dir);
            } catch (const std::ios_base::failure &) {
                return;
            }
            lock.lock();
        }
    }
};

directory_watches::directory_watches(notify fn) : impl(std::make_unique<state>(fn)) {}
directory_watches::~directory_watches() = default;
void directory_watches::replace(directory dir, str name, str_view remove) {
    impl->replace(std::move(dir), std::move(name), remove);
}
} // namespace ssho::export_fs
