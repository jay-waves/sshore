#include "yamux.hpp"
#include "byte_order.hpp"

using namespace ssho;
using namespace ssho::yamux;

int main() {
    session sender(role::client);
    const auto id = sender.open_stream();
    frame next;
    if (!sender.pop_outbound(&next) ||
        !sender.receive({{frame_type::window_update, ack, id, 5}, {}}))
        return 1;

    // Only one packet fits. Expiry must refund the prefix as well as the payload.
    const arr<std::byte, 3> packet{std::byte{1}, std::byte{2}, std::byte{3}};
    const deadline expires{};
    if (!sender.write_datagram(id, packet, expires) ||
        sender.write_datagram(id, {}, deadline::max()) || !sender.pop_outbound(&next) ||
        !sender.discard_expired(next, expires) || sender.pop_outbound(&next))
        return 2;

    if (!sender.write_datagram(id, packet, expires) || !sender.pop_outbound(&next) ||
        sender.discard_expired(next, expires - std::chrono::milliseconds(1)) ||
        next.header.length != 5 || next.payload.size() != 5 ||
        load_uint<u16>(next.payload.data()) != packet.size() ||
        !std::equal(packet.begin(), packet.end(), next.payload.begin() + 2))
        return 3;

    // A partial window cannot admit even the prefix of the next datagram.
    if (!sender.receive({{frame_type::window_update, 0, id, 2}, {}}) ||
        sender.write_datagram(id, packet, expires) || sender.pop_outbound(&next))
        return 4;
    if (!sender.write_datagram(id, {}, deadline::max()) || !sender.pop_outbound(&next) ||
        sender.discard_expired(next, expires) || next.payload.size() != 2 ||
        load_uint<u16>(next.payload.data()) != 0)
        return 5;
}
