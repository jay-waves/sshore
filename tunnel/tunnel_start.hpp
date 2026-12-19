#pragma once
#include "byte_order.hpp"
#include "coroutines.hpp"
#include "tunnel_setup.hpp"
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/corosio/timeout.hpp>
#include <chrono>
#include <iostream>
#include <span>
#include <utility>

namespace ssho {
// Stream 1 belongs to the SSH/WSL initiator, including on reverse tunnels.
// Both halves close after setup. Subsequent streams use the normal flow codec.
enum class tunnel_role : u8 { capture = 1, forward = 2 };

template<class Mux>
class tunnel_start {
    using stream = typename Mux::stream;
    opt<stream> pending;
    static constexpr u8 version = 1;
    static error_code invalid() { return std::make_error_code(std::errc::protocol_error); }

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
                if (!setup.resource.empty()) {
                    if (!valid_resource(setup.resource))
                        co_return {invalid()};
                    setup.resource.copy(reinterpret_cast<char *>(packet.data() + 5), 64);
                }
            } else {
                store_uint(packet.data() + 3, setup.target);
            }
            auto channel = mux.open_stream(std::as_bytes(std::span(packet).first(size)));
            if (channel.id() != 1)
                co_return {invalid()};
            arr<u8, 3> ack{};
            auto [error, n] = co_await capy::read(channel, capy::mutable_buffer(ack.data(), ack.size()));
            if (error || n != ack.size() || ack[0] != version)
                co_return {error ? error : invalid()};
            const auto slot = load_uint<u16>(ack.data() + 1);
            if (slot == 65535 || reverse != (slot != 0) || (reverse && setup.slot && setup.slot != slot))
                co_return {invalid()};
            if (reverse)
                setup.slot = slot;
            co_return {error_code{}};
        }

        auto [error, channel] = co_await mux.accept_stream();
        if (error || channel.id() != 1)
            co_return {error ? error : invalid()};
        auto [ec, n] = co_await capy::read(channel, capy::mutable_buffer(packet.data(), size));
        if (ec || n != size || packet[0] != version || packet[1] != u8(local) ||
            packet[2] < 1 || packet[2] > 4)
            co_return {ec ? ec : invalid()};
        setup.profile = packet[2];
        if (reverse) {
            setup.slot = load_uint<u16>(packet.data() + 3);
            str_view key(reinterpret_cast<const char *>(packet.data() + 5), 64);
            if (setup.slot == 65535)
                co_return {invalid()};
            if (valid_resource(key))
                setup.resource = key;
            else if (!setup.slot || key.find_first_not_of('\0') != key.npos)
                co_return {invalid()};
        } else {
            setup.target = load_uint<u32>(packet.data() + 3);
            if (!valid_target(setup.target))
                co_return {invalid()};
        }
        pending.emplace(std::move(channel));
        co_return {error_code{}};
    }

public:
    task<results<>> begin(Mux &mux, tunnel_role local, tunnel_setup &setup) {
        co_return co_await csio::timeout(exchange(mux, local, setup), std::chrono::seconds(30));
    }

    task<results<>> confirm(u16 slot, bool *announced) {
        if (!pending) {
            if (announced && *announced)
                co_return {error_code{}};
            if (!(std::cout << (slot ? "READY " + tunnel_ip(slot) : "READY") << std::endl))
                co_return {std::make_error_code(std::errc::broken_pipe)};
            if (announced)
                *announced = true;
            co_return {error_code{}};
        }
        arr<u8, 3> ack{version};
        store_uint(ack.data() + 1, slot);
        auto [ec, n] = co_await capy::write(*pending, capy::const_buffer(ack.data(), ack.size()));
        if (ec || n != ack.size())
            co_return {ec ? ec : invalid()};
        pending->close_write();
        pending.reset();
        co_return {error_code{}};
    }
};
}
