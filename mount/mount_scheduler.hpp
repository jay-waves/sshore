#pragma once

#include "types.hpp"
#include <atomic>
#include <condition_variable>
#include <mutex>

namespace ssho {
// One libssh session has exactly one owner. FIFO within each class, alternating
// when both classes have work. No network operation holds the queue mutex.
class session_queue {
    struct tickets {
        u64 issued{}, serving{};
        bool empty() const { return issued == serving; }
    };
    arr<tickets, 2> queues{};
    std::mutex mutex;
    std::condition_variable ready;
    bool busy{}, next{};
    std::atomic_uint interactive{};

  public:
    bool pending() const { return interactive.load() != 0; }

    void lock(bool bulk = false) {
        std::unique_lock guard(mutex);
        auto &q = queues[bulk];
        const auto ticket = q.issued++;
        if (!bulk)
            ++interactive;
        ready.wait(guard, [&] {
            return !busy && ticket == q.serving && (next == bulk || queues[next].empty());
        });
        ++q.serving;
        if (!bulk)
            --interactive;
        next = !bulk;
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
