#pragma once

#include "types.hpp"
#include <algorithm>
#include <condition_variable>
#include <deque>
#include <exception>
#include <functional>
#include <mutex>
#include <thread>
#include <utility>

namespace ssho::export_fs {
// One producer owns the handle table. A run of positional reads borrows it
// until drain(), so a later close or mutation cannot overtake any reader.
class parallel_reads {
    using job = std::move_only_function<void()>;
    std::mutex mutex;
    std::condition_variable_any work;
    std::condition_variable progress;
    std::deque<job> waiting;
    usize running{};
    std::exception_ptr failure;
    vec<std::jthread> workers;

    void run(std::stop_token stop) {
        std::unique_lock lock(mutex);
        while (work.wait(lock, stop, [&] { return !waiting.empty(); })) {
            auto read = std::move(waiting.front());
            waiting.pop_front();
            ++running;
            lock.unlock();
            try {
                read();
            } catch (...) {
                lock.lock();
                failure = std::current_exception();
                waiting.clear();
            }
            if (!lock.owns_lock())
                lock.lock();
            --running;
            progress.notify_one();
        }
    }

  public:
    void submit(job read) {
        static const auto limit = std::clamp(std::thread::hardware_concurrency(), 4u, 16u);
        std::unique_lock lock(mutex);
        progress.wait(lock, [&] { return failure || waiting.size() + running < 256; });
        if (failure)
            std::rethrow_exception(failure);
        // Grow with actual concurrency. A single open/read/close needs one worker.
        if (workers.size() < limit && running + waiting.size() >= workers.size())
            workers.emplace_back([this](std::stop_token stop) { run(stop); });
        waiting.push_back(std::move(read));
        work.notify_one();
    }

    void drain() {
        if (workers.empty())
            return;
        std::unique_lock lock(mutex);
        progress.wait(lock, [&] { return waiting.empty() && !running; });
        if (failure)
            std::rethrow_exception(failure);
    }
};
} // namespace ssho::export_fs
