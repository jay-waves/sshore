#pragma once
#include "mount_io.hpp"
#include <boost/capy/ex/work_guard.hpp>
#include <thread>

namespace ssho {

// One Corosio runner per mounted session. Filesystem callbacks submit RPCs
// from other threads. The monitor waits on this same executor.
class mount_loop {
public:
    enum class mode { rpc, scopes };
    csio::io_context &context;
    mount_pipes pipes;

private:
    capy::work_guard<csio::io_context::executor_type> guard_;
    std::jthread runner_;

public:
    mount_loop(csio::io_context &ctx, mode input, std::uintptr_t stop_pipe = 0)
        : context(ctx), pipes(ctx, input == mode::scopes, stop_pipe), guard_(ctx.get_executor()),
          runner_([&ctx] { ctx.run(); }) {}

    ~mount_loop() {
        pipes.shutdown();
        guard_.reset();
        // runner_ joins before the descriptors are destroyed.
    }
};
} // namespace ssho
