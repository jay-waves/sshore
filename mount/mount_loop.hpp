#pragma once
#include "mount_io.hpp"
#include <boost/capy/ex/work_guard.hpp>
#include <boost/corosio/timeout.hpp>
#include <boost/capy/cond.hpp>
#include <chrono>
#include <cstdio>
#include <thread>
#include <utility>

namespace ssho {

// One Corosio runner per mounted session. Filesystem callbacks submit RPCs
// from other threads. The monitor waits on this same executor.
class mount_loop {
public:
    enum class mode { rpc, scopes };
    csio::io_context &context;
    mount_pipes pipes;
    using reader = task<results<usize>>(mount_pipes &, capy::mutable_buffer);
    reader *read_filter{};

private:
    capy::work_guard<csio::io_context::executor_type> guard_;
    std::jthread runner_;

public:
    mount_loop(csio::io_context &ctx, mode input, std::uintptr_t stop_pipe = 0)
        : context(ctx), pipes(ctx, input == mode::scopes, stop_pipe), guard_(ctx.get_executor()),
          runner_([&ctx] { ctx.run(); }) {}

private:
    // Bound the entire exchange, including fragmented frames and writer admission.
    task<results<>> rpc_work(task<results<>> work, bool ssh) {
        if (pipes.closed()) co_return {errors::operation_canceled};
        auto [ec] = co_await csio::timeout(std::move(work), std::chrono::seconds(30));
        if (!ssh && ec == capy::cond::timeout) std::fputs("RPC stream timed out\n", stderr);
        co_return {ec};
    }

public:
    void submit_rpc(auto make_work, bool ssh, auto complete) {
        auto launch = capy::run_async(context.get_executor(), std::move(complete));
        std::move(launch)(rpc_work(make_work(), ssh));
    }

    ~mount_loop() {
        pipes.shutdown();
        guard_.reset();
        // runner_ joins before the descriptors are destroyed.
    }
};
} // namespace ssho
