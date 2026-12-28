#pragma once

#include "types.hpp"
#include <algorithm>
#include <atomic>
#include <condition_variable>
#include <mutex>

namespace ssho {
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
} // namespace ssho
