#pragma once
#include "byte_order.hpp"
#include "coroutines.hpp"
#include "tunnel.hpp"
#include "yamux_stream.hpp"

#include <boost/capy/cond.hpp>
#include <boost/capy/ex/async_waker.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/when_any.hpp>
#include <boost/corosio/timeout.hpp>
#include <spdlog/spdlog.h>

#include <chrono>
#include <iostream>
#include <span>
#include <stop_token>
#include <utility>
#include <variant>

namespace ssho {
// Stream 1 belongs to the SSH/WSL initiator, including on reverse tunnels.
// Both halves close after setup. Subsequent streams use the normal flow codec.
enum class tunnel_role : u8 { capture = 1, forward = 2 };

template<class Mux>
class tunnel_start {
    using stream = typename Mux::stream;
    opt<stream> pending;
    static constexpr u8 version = 1;

    task<results<>> exchange(Mux &mux, tunnel_role local, tunnel_setup &setup) {
        const bool initiating = setup.profile != 0;
        const bool reverse = initiating ? local == tunnel_role::forward : local == tunnel_role::capture;
        const auto destination = reverse ? tunnel_role::capture : tunnel_role::forward;
        // version, receiving role, profile, then IPv4 or pinned slot and resource key
        arr<u8, 69> packet{};
        const usize size = reverse ? packet.size() : 7;
        if (initiating) {
            packet[0] = version;
            packet[1] = u8(destination);
            packet[2] = setup.profile;
            if (reverse) {
                store_uint(packet.data() + 3, setup.slot);
                if (!valid_resource(setup.resource))
                    co_return {errors::protocol_error};
                setup.resource.copy(reinterpret_cast<char *>(packet.data() + 5), 64);
            } else {
                store_uint(packet.data() + 3, setup.target);
            }
            auto channel = mux.open_stream(std::as_bytes(std::span(packet).first(size)));
            if (channel.id() != 1)
                co_return {errors::protocol_error};
            arr<u8, 3> ack{};
            auto [error, n] = co_await capy::read(channel, capy::mutable_buffer(ack.data(), ack.size()));
            if (error || n != ack.size() || ack[0] != version)
                co_return {error ? error : errors::protocol_error};
            const auto slot = load_uint<u16>(ack.data() + 1);
            if (slot == 65535 || reverse != (slot != 0) || (reverse && setup.slot && setup.slot != slot))
                co_return {errors::protocol_error};
            if (reverse)
                setup.slot = slot;
            co_return {error_code{}};
        }

        auto [error, channel] = co_await mux.accept_stream();
        if (error || channel.id() != 1)
            co_return {error ? error : errors::protocol_error};
        auto [ec, n] = co_await capy::read(channel, capy::mutable_buffer(packet.data(), size));
        if (ec || n != size || packet[0] != version || packet[1] != u8(local) ||
            packet[2] < 1 || packet[2] > 4)
            co_return {ec ? ec : errors::protocol_error};
        setup.profile = packet[2];
        if (reverse) {
            setup.slot = load_uint<u16>(packet.data() + 3);
            str_view key(reinterpret_cast<const char *>(packet.data() + 5), 64);
            if (setup.slot == 65535 || !valid_resource(key))
                co_return {errors::protocol_error};
            setup.resource = key;
        } else {
            setup.target = load_uint<u32>(packet.data() + 3);
            if (!valid_target(setup.target))
                co_return {errors::protocol_error};
        }
        pending.emplace(std::move(channel));
        co_return {error_code{}};
    }

public:
    auto begin(Mux &mux, tunnel_role local, tunnel_setup &setup) {
        return csio::timeout(exchange(mux, local, setup), std::chrono::seconds(30));
    }

    task<results<>> confirm(u16 slot, bool *announced) {
        if (!pending) {
            if (announced && *announced)
                co_return {error_code{}};
            if (!(std::cout << "READY " << tunnel_ip(slot) << std::endl))
                co_return {errors::broken_pipe};
            if (announced)
                *announced = true;
            co_return {error_code{}};
        }
        arr<u8, 3> ack{version};
        store_uint(ack.data() + 1, slot);
        auto [ec, n] = co_await capy::write(*pending, capy::const_buffer(ack.data(), ack.size()));
        if (ec || n != ack.size())
            co_return {ec ? ec : errors::protocol_error};
        pending->close_write();
        pending.reset();
        co_return {error_code{}};
    }
};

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
            co_return {error_code{}, errors::io_error};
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
