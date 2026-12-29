#include "probes.hpp"
#include "yamux.hpp"
#include "byte_order.hpp"

#include <algorithm>
#include <limits>

namespace ssho::yamux {
arr<octet, header_size> encode_header(const frame_header &header) {
    arr<octet, header_size> bytes{};
    bytes[0] = octet{0};
    bytes[1] = static_cast<octet>(header.type);
    store_uint(bytes.data() + 2, header.flags);
    store_uint(bytes.data() + 4, header.stream_id);
    store_uint(bytes.data() + 8, header.length);
    return bytes;
}

bool decode_header(std::span<const octet, header_size> bytes, frame_header *header) {
    if (header == nullptr || bytes[0] != octet{0})
        return false;
    const auto type_value = std::to_integer<uint8_t>(bytes[1]);
    if (type_value > static_cast<uint8_t>(frame_type::go_away))
        return false;

    frame_header decoded{static_cast<frame_type>(type_value), load_uint<uint16_t>(bytes.data() + 2),
                         load_uint<uint32_t>(bytes.data() + 4), load_uint<uint32_t>(bytes.data() + 8)};
    constexpr uint16_t all_flags = syn | ack | fin | rst;
    if ((decoded.flags & ~all_flags) != 0)
        return false;
    const uint16_t allowed_flags = decoded.type == frame_type::data            ? fin | rst
                                   : decoded.type == frame_type::window_update ? syn | ack
                                   : decoded.type == frame_type::ping          ? ack
                                                                               : 0;
    if ((decoded.flags & ~allowed_flags) != 0)
        return false;
    if (decoded.type == frame_type::data && decoded.length > max_frame_size)
        return false;
    if (decoded.type == frame_type::data && decoded.stream_id == 0)
        return false;
    if ((decoded.type == frame_type::ping || decoded.type == frame_type::go_away) &&
        decoded.stream_id != 0)
        return false;
    if (decoded.type == frame_type::data && (decoded.flags & (fin | rst)) == (fin | rst))
        return false;
    if (decoded.type == frame_type::data && (decoded.flags & rst) != 0 && decoded.length != 0)
        return false;
    if (decoded.type == frame_type::window_update && (decoded.flags & (syn | ack)) == (syn | ack))
        return false;
    *header = decoded;
    return true;
}

session::session(role role, uint32_t stream_window)
    : next_stream_id_(role == role::client ? 1U : 2U), role_(role),
      stream_window_(std::clamp(stream_window, 1U, max_frame_size)) {}

void session::queue(frame_header header, bytes_view payload) {
    SSHO_ZONE("Yamux enqueue", payload.size());
    frame frame;
    frame.header = header;
    frame.payload.assign(payload.begin(), payload.end());
    outbound_.push_back(std::move(frame));
}

uint32_t session::open_stream(bytes_view request) {
    if (request.size() > std::min(stream_window_, default_window_size))
        return 0;
    if (closed_ || next_stream_id_ == 0 ||
        next_stream_id_ > std::numeric_limits<uint32_t>::max() - 2) {
        closed_ = true;
        return 0;
    }
    const uint32_t id = next_stream_id_;
    next_stream_id_ += 2;
    stream_state stream;
    stream.receive_window = stream_window_;
    stream.locally_initiated = true;
    stream.local_fin = !request.empty();
    streams_.emplace(id, std::move(stream));
    queue({frame_type::window_update, syn, id, stream_window_});
    // The request is half-closed. No subsequent write can spend the ACK's
    // advertised credit again, even when its window differs from ours.
    if (!request.empty())
        queue({frame_type::data, fin, id, u32(request.size())}, request);
    return id;
}

bool session::accept_stream(uint32_t *stream_id) {
    if (stream_id == nullptr || accepted_.empty())
        return false;
    *stream_id = accepted_.front();
    accepted_.pop_front();
    return true;
}

bool session::receive(frame frame) {
    SSHO_ZONE("Yamux receive", frame.payload.size());
    const frame_header &header = frame.header;
    if (closed_ || frame.payload.size() != (header.type == frame_type::data ? header.length : 0) ||
        (header.type == frame_type::data && header.length > max_frame_size))
        return false;

    if (header.type == frame_type::ping) {
        if ((header.flags & ack) == 0)
            queue({frame_type::ping, ack, 0, header.length});
        return true;
    }
    if (header.type == frame_type::go_away) {
        closed_ = true;
        return true;
    }
    if (header.stream_id == 0)
        return false;

    auto it = streams_.find(header.stream_id);
    if (header.type == frame_type::window_update && (header.flags & syn) != 0) {
        const bool remote_uses_odd_ids = role_ == role::server;
        if (((header.stream_id & 1U) != 0) != remote_uses_odd_ids)
            return false;
        if (header.stream_id <= last_remote_id_ || header.length == 0 || header.length > max_frame_size)
            return false;
        stream_state stream;
        stream.send_window = header.length;
        stream.receive_window = stream_window_;
        stream.opened = true;
        stream.locally_initiated = false;
        auto [inserted, ok] = streams_.emplace(header.stream_id, std::move(stream));
        (void)inserted;
        if (!ok)
            return false;
        last_remote_id_ = header.stream_id;
        accepted_.push_back(header.stream_id);
        queue({frame_type::window_update, ack, header.stream_id, stream_window_});
        return true;
    }
    // A reset may cross data or window updates already in flight. Stream
    // IDs increase by two, so retired IDs need no per-flow tombstones.
    if (it == streams_.end()) {
        const bool local = (header.stream_id & 1U) == (next_stream_id_ & 1U);
        return local ? header.stream_id < next_stream_id_ : header.stream_id <= last_remote_id_;
    }
    stream_state &stream = it->second;
    if (stream.reset)
        return true;

    if (header.type == frame_type::window_update) {
        if ((header.flags & ack) != 0) {
            if (stream.opened || header.length == 0 || header.length > max_frame_size)
                return false;
            stream.send_window = header.length;
            stream.opened = true;
            return true;
        }
        if (header.length == 0 ||
            header.length > std::numeric_limits<uint32_t>::max() - stream.send_window)
            return false;
        stream.send_window += header.length;
        return true;
    }
    if (header.type != frame_type::data || !stream.opened || stream.remote_fin ||
        header.length > stream.receive_window)
        return false;
    if ((header.flags & rst) != 0) {
        stream.reset = true;
        stream.received.clear();
        stream.received_offset = 0;
        stream.received_size = 0;
        stream.remote_fin = true;
        stream.local_fin = true;
        return true;
    }
    stream.receive_window -= header.length;
    if (!frame.payload.empty()) {
        stream.received_size += frame.payload.size();
        stream.received.push_back(std::move(frame.payload));
    }
    if ((header.flags & fin) != 0)
        stream.remote_fin = true;
    return true;
}

size_t session::write(uint32_t stream_id, bytes_view data) {
    auto it = streams_.find(stream_id);
    if (closed_ || it == streams_.end())
        return 0;
    stream_state &stream = it->second;
    if (!stream.opened || stream.local_fin || stream.reset || data.empty())
        return 0;
    const size_t count =
        std::min<size_t>({data.size(), stream.send_window, static_cast<size_t>(max_frame_size)});
    if (count == 0)
        return 0;
    stream.send_window -= static_cast<uint32_t>(count);
    queue({frame_type::data, 0, stream_id, static_cast<uint32_t>(count)}, data.first(count));
    return count;
}

// Reserve credit for both the length and payload. Until transport starts writing,
// the entire datagram can still be discarded without breaking stream framing.
bool session::write_datagram(u32 id, bytes_view packet, deadline expires) {
    SSHO_ZONE("Yamux datagram", packet.size());
    const auto size = packet.size() + sizeof(u16);
    if (packet.size() > std::numeric_limits<u16>::max() || !is_writable(id, size))
        return false;
    frame data{{frame_type::data, 0, id, u32(size)}, vec<octet>(size), expires};
    store_uint(data.payload.data(), u16(packet.size()));
    std::ranges::copy(packet, data.payload.begin() + sizeof(u16));
    outbound_.push_back(std::move(data));
    streams_.at(id).send_window -= u32(size);
    return true;
}

bool session::discard_expired(const frame &queued, deadline now) {
    if (queued.expires == deadline::max() || now < queued.expires)
        return false;
    // An unsent packet will never receive a peer window update.
    if (auto it = streams_.find(queued.header.stream_id); it != streams_.end())
        it->second.send_window += queued.header.length;
    return true;
}

size_t session::read(uint32_t stream_id, std::span<octet> output) {
    SSHO_ZONE("Yamux read", output.size());
    auto it = streams_.find(stream_id);
    if (it == streams_.end() || output.empty())
        return 0;
    stream_state &stream = it->second;
    if (stream.reset)
        return 0;
    const size_t count = std::min(output.size(), stream.received_size);
    size_t copied = 0;
    while (copied < count) {
        auto &frame = stream.received.front();
        const size_t available = frame.size() - stream.received_offset;
        const size_t chunk = std::min(count - copied, available);
        std::copy_n(frame.data() + stream.received_offset, chunk, output.data() + copied);
        copied += chunk;
        stream.received_offset += chunk;
        stream.received_size -= chunk;
        if (stream.received_offset == frame.size()) {
            stream.received.pop_front();
            stream.received_offset = 0;
        }
    }
    if (count != 0) {
        // Batch credit while the peer can still send a maximum-sized datagram.
        constexpr auto datagram = std::numeric_limits<u16>::max() + sizeof(u16);
        const auto credit = stream_window_ - stream.receive_window - u32(stream.received_size);
        if (credit < 4 * 1024 && stream.receive_window >= datagram)
            return count;
        stream.receive_window += credit;
        // Consecutive reads (e.g. UDP length and payload) can return credit together.
        if (!outbound_.empty()) {
            auto &last = outbound_.back().header;
            if (last.type == frame_type::window_update && last.flags == 0 &&
                last.stream_id == stream_id && credit <= max_frame_size - last.length) {
                last.length += credit;
                return count;
            }
        }
        queue({frame_type::window_update, 0, stream_id, credit});
    }
    return count;
}

bool session::is_remote_closed(uint32_t stream_id) const {
    const auto it = streams_.find(stream_id);
    return it == streams_.end() || it->second.remote_fin || it->second.reset;
}

bool session::is_local_closed(uint32_t stream_id) const {
    const auto it = streams_.find(stream_id);
    return it == streams_.end() || it->second.local_fin;
}

bool session::is_writable(uint32_t stream_id, size_t required) const {
    const auto it = streams_.find(stream_id);
    return !closed_ && it != streams_.end() && it->second.opened && !it->second.local_fin &&
           !it->second.reset && it->second.send_window >= required;
}

bool session::is_closed() const {
    return closed_;
}

bool session::close_write(uint32_t stream_id) {
    auto it = streams_.find(stream_id);
    if (it == streams_.end() || !it->second.opened || it->second.local_fin || it->second.reset)
        return false;
    it->second.local_fin = true;
    queue({frame_type::data, fin, stream_id, 0});
    return true;
}

void session::reset(uint32_t stream_id) {
    auto it = streams_.find(stream_id);
    if (it == streams_.end() || it->second.reset)
        return;
    it->second.reset = true;
    it->second.local_fin = true;
    it->second.remote_fin = true;
    it->second.received.clear();
    it->second.received_offset = 0;
    it->second.received_size = 0;
    queue({frame_type::data, rst, stream_id, 0});
}

bool session::pop_outbound(frame *frame) {
    if (frame == nullptr || outbound_.empty())
        return false;
    *frame = std::move(outbound_.front());
    outbound_.pop_front();
    return true;
}

} // namespace ssho::yamux
