#pragma once
#include "coroutines.hpp"
#include "yamux_stream.hpp"
#include <boost/capy/cond.hpp>
#include <boost/capy/ex/async_waker.hpp>
#include <boost/capy/when_any.hpp>
#include <spdlog/spdlog.h>
#include <stop_token>
#include <utility>
#include <variant>

namespace ssho {

// Only the session executor admits and retires flows. The accept loops have
// already exited when the session requests cancellation and joins the group.
class tunnel_flows {
    csio::io_context::executor_type executor_;
    std::stop_source stop_;
    capy::async_waker drained_;
    usize active_{};

    struct completion {
        tunnel_flows *group;
        const char *name;
        spdlog::level::level_enum level;

        completion(tunnel_flows &owner, const char *name, spdlog::level::level_enum level)
            : group(&owner), name(name), level(level) { ++group->active_; }
        completion(completion &&other) noexcept
            : group(std::exchange(other.group, nullptr)), name(other.name), level(other.level) {}

        // Capy invokes the handler before destroying the task frame. Retire
        // here so stream destructors and failed launches are accounted for.
        ~completion() {
            if (group && !--group->active_ && group->stop_.stop_requested())
                group->drained_.wake();
        }

        void operator()(std::exception_ptr error) const noexcept {
            if (error) spdlog::error("{} raised an exception", name);
        }
        void operator()(results<> result) const noexcept {
            auto [ec] = result;
            if (ec && ec != capy::cond::canceled && !group->stop_.stop_requested())
                spdlog::log(level, "{} ended: {}", name, ec.message());
        }
    };

public:
    explicit tunnel_flows(csio::io_context &context) : executor_(context.get_executor()) {}

    // Construct the child inside the launcher to use Capy's frame allocator.
    auto launch(const char *name, spdlog::level::level_enum level = spdlog::level::debug) {
        return capy::run_async(executor_, stop_.get_token(), completion(*this, name, level));
    }

    auto stop_and_join() {
        stop_.request_stop();
        if (!active_) drained_.wake();
        return drained_.wait();
    }
};

template<class Transport, class Service>
int run_tunnel_loop(csio::io_context &context, Transport &transport, yamux::role role, Service serve) {
    yamux::multiplexer<Transport> mux(transport, role);
    tunnel_flows flows(context);
    auto session = [&]() -> task<results<>> {
        // when_any races successes. Record the first exit, including failure,
        // before cancellation of the other branch can obscure its cause.
        auto watch = [&](task<results<>> work) -> task<results<error_code>> {
            try {
                auto [ec] = co_await std::move(work);
                co_return {error_code{}, mux.failure() ? mux.failure() : ec};
            } catch (const std::exception &e) {
                spdlog::error("Tunnel session failed: {}", e.what());
            } catch (...) {
                spdlog::error("Tunnel session failed with an unknown exception");
            }
            co_return {error_code{}, std::make_error_code(std::errc::io_error)};
        };
        auto outcome = co_await capy::when_any(watch(mux.run()), watch(serve(mux, flows)));
        mux.shutdown();
        (void)co_await flows.stop_and_join();
        auto error = std::visit([](error_code ec) { return ec; }, outcome);
        if (error == capy::error::eof) error.clear();
        co_return {error};
    };
    return run(context, session());
}
} // namespace ssho
