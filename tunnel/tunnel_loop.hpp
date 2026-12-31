#pragma once
#include "coroutines.hpp"
#include "yamux_stream.hpp"
#include <boost/capy/when_any.hpp>
#include <memory>
#include <spdlog/spdlog.h>

namespace ssho {

// A forwarded stream borrows its multiplexer through the final completion.
struct flow_completion {
    const char *name;
    spdlog::level::level_enum level = spdlog::level::debug;
    std::shared_ptr<void> owner{};

    void operator()(std::exception_ptr error) const noexcept {
        if (error) spdlog::error("{} raised an exception", name);
    }
    void operator()(results<> result) const noexcept {
        auto [ec] = result;
        if (ec && ec != capy::error::canceled)
            spdlog::log(level, "{} ended: {}", name, ec.message());
    }
};

// Capture and forward share one Corosio runner. Ending either the transport
// or the local service cancels the other before the session is released.
template<class Transport, class Service>
int run_tunnel_loop(csio::io_context &context, Transport &transport, yamux::role role, Service serve) {
    auto mux = std::make_shared<yamux::multiplexer<Transport>>(transport, role);
    auto session = [&]() -> task<results<>> {
        (void)co_await capy::when_any(mux->run(), serve(mux));
        auto error = mux->failure();
        mux->shutdown();
        if (error == capy::error::eof) error.clear();
        co_return {error};
    };
    return run(context, session());
}
} // namespace ssho
