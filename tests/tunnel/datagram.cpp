#include <doctest/doctest.h>
#include "yamux.hpp"
#include "byte_order.hpp"
#include <algorithm>
#include <utility>

using namespace ssho;
using namespace ssho::yamux;

TEST_CASE("tunnel-datagram: split reads return one credit update after the ACK") {
    session sender(role::client, 5), receiver(role::server, 5);
    const auto id = sender.open_stream();
    frame next;
    REQUIRE(sender.pop_outbound(&next));
    REQUIRE(receiver.receive(std::move(next)));
    REQUIRE(receiver.receive({{frame_type::data, 0, id, 5}, vec<std::byte>(5)}));
    arr<std::byte, 2> prefix{};
    arr<std::byte, 3> payload{};
    REQUIRE(receiver.read(id, prefix) == prefix.size());
    REQUIRE(receiver.read(id, payload) == payload.size());
    REQUIRE(receiver.pop_outbound(&next));
    CHECK(next.header.flags == ack);
    CHECK(next.header.length == 5);
    REQUIRE(receiver.pop_outbound(&next));
    CHECK(next.header.type == frame_type::window_update);
    CHECK(next.header.stream_id == id);
    CHECK(next.header.flags == 0);
    CHECK(next.header.length == 5);
    CHECK_FALSE(receiver.pop_outbound(&next));
}

TEST_CASE("tunnel-datagram: batch consumed credit without stranding a large packet") {
    session receiver(role::server, 65540);
    frame next;
    REQUIRE(receiver.receive({{frame_type::window_update, syn, 1, 65540}, {}}));
    REQUIRE(receiver.pop_outbound(&next));
    arr<std::byte, 2> bytes{};
    REQUIRE(receiver.receive({{frame_type::data, 0, 1, 2}, vec<std::byte>(2)}));
    REQUIRE(receiver.read(1, bytes) == 2);
    CHECK_FALSE(receiver.pop_outbound(&next));
    REQUIRE(receiver.receive({{frame_type::data, 0, 1, 4}, vec<std::byte>(4)}));
    REQUIRE(receiver.read(1, bytes) == 2);
    REQUIRE(receiver.pop_outbound(&next));
    CHECK(next.header.type == frame_type::window_update);
    CHECK(next.header.length == 4);
}

TEST_CASE("tunnel-datagram: setup reaches peer before SYN ACK") {
    // Setup must reach the receiver without a return trip for SYN ACK.
    session initiator(role::client), peer(role::server);
    const arr<std::byte, 3> setup{std::byte{1}, std::byte{2}, std::byte{3}};
    auto first = initiator.open_stream(setup);
    frame opening;
    u32 received{};
    arr<std::byte, 3> bytes{};
    REQUIRE(first == 1);
    REQUIRE(initiator.pop_outbound(&opening));
    REQUIRE(peer.receive(std::move(opening)));
    REQUIRE(peer.accept_stream(&received));
    REQUIRE(received == first);
    REQUIRE(initiator.pop_outbound(&opening));
    REQUIRE(peer.receive(std::move(opening)));
    REQUIRE(peer.read(first, bytes) == bytes.size());
    REQUIRE(bytes == setup);
    REQUIRE(peer.is_remote_closed(first));
    REQUIRE(peer.pop_outbound(&opening));
    REQUIRE(initiator.receive(std::move(opening)));
    REQUIRE(initiator.write(first, setup) == 0);
}

TEST_CASE("tunnel-datagram: oversized payload cannot truncate the length prefix") {
    session sender(role::client);
    const auto id = sender.open_stream();
    frame next;
    REQUIRE(sender.pop_outbound(&next));
    REQUIRE(sender.receive({{frame_type::window_update, ack, id, max_frame_size}, {}}));
    const vec<std::byte> oversized(65536);
    CHECK_FALSE(sender.write_datagram(id, oversized, deadline::max()));
    CHECK_FALSE(sender.pop_outbound(&next));
    CHECK(sender.write_datagram(id, {}, deadline::max()));
}

TEST_CASE("tunnel-datagram: expiry refunds the prefix and payload atomically") {
    session sender(role::client);
    const auto id = sender.open_stream();
    frame next;
    REQUIRE(sender.pop_outbound(&next));
    REQUIRE(sender.receive({{frame_type::window_update, ack, id, 5}, {}}));

    // Only one packet fits. Expiry must refund the prefix as well as the payload.
    const arr<std::byte, 3> packet{std::byte{1}, std::byte{2}, std::byte{3}};
    const deadline expires{};
    REQUIRE(sender.write_datagram(id, packet, expires));
    REQUIRE_FALSE(sender.write_datagram(id, {}, deadline::max()));
    REQUIRE(sender.pop_outbound(&next));
    REQUIRE(sender.discard_expired(next, expires));
    REQUIRE_FALSE(sender.pop_outbound(&next));

    REQUIRE(sender.write_datagram(id, packet, expires));
    REQUIRE(sender.pop_outbound(&next));
    REQUIRE_FALSE(sender.discard_expired(next, expires - std::chrono::milliseconds(1)));
    REQUIRE(next.header.length == 5);
    REQUIRE(next.payload.size() == 5);
    REQUIRE(load_uint<u16>(next.payload.data()) == packet.size());
    REQUIRE(std::equal(packet.begin(), packet.end(), next.payload.begin() + 2));

    // A partial window cannot admit even the prefix of the next datagram.
    REQUIRE(sender.receive({{frame_type::window_update, 0, id, 2}, {}}));
    REQUIRE_FALSE(sender.write_datagram(id, packet, expires));
    REQUIRE_FALSE(sender.pop_outbound(&next));
    REQUIRE(sender.write_datagram(id, {}, deadline::max()));
    REQUIRE(sender.pop_outbound(&next));
    REQUIRE_FALSE(sender.discard_expired(next, expires));
    REQUIRE(next.payload.size() == 2);
    REQUIRE(load_uint<u16>(next.payload.data()) == 0);
}
