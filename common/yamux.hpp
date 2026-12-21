#pragma once
#include "types.hpp"

#include <array>
#include <chrono>
#include <cstddef>
#include <cstdint>
#include <deque>
#include <map>
#include <span>
#include <vector>

namespace ssho::yamux {

inline constexpr size_t header_size = 12;
inline constexpr uint32_t default_window_size = 256 * 1024;
inline constexpr uint32_t max_frame_size = 1024 * 1024;

enum class frame_type : uint8_t {
    data = 0,
    window_update = 1,
    ping = 2,
    go_away = 3,
};

enum frame_flag : uint16_t {
    syn = 1,
    ack = 2,
    fin = 4,
    rst = 8,
};

struct frame_header {
    frame_type type;
    uint16_t flags;
    uint32_t stream_id;
    uint32_t length;
};

arr<std::byte, header_size> encode_header(const frame_header &header);
bool decode_header(std::span<const std::byte, header_size> bytes, frame_header *header);

using deadline = std::chrono::steady_clock::time_point;

struct frame {
    frame_header header{};
    vec<std::byte> payload;
    deadline expires = deadline::max();
};

enum class role { client, server };

class session final {
public:
    explicit session(role role, uint32_t stream_window = default_window_size);

    // A complete small request can follow SYN immediately, before the ACK.
    uint32_t open_stream(std::span<const std::byte> request = {});
    bool accept_stream(uint32_t *stream_id);
    bool receive(frame frame);
    size_t write(uint32_t stream_id, std::span<const std::byte> data);
    bool write_datagram(u32 id, bytes_view packet, deadline expires);
    bool discard_expired(const frame &queued, deadline now);
    size_t read(uint32_t stream_id, std::span<std::byte> output);
    bool is_remote_closed(uint32_t stream_id) const;
    bool is_local_closed(uint32_t stream_id) const;
    bool is_writable(uint32_t stream_id, size_t required = 1) const;
    bool is_closed() const;
    bool close_write(uint32_t stream_id);
    void reset(uint32_t stream_id);
    void release(uint32_t id) { streams_.erase(id); }
    bool pop_outbound(frame *frame);

private:
    struct stream_state {
        uint32_t send_window = 0;
        uint32_t receive_window = 0;
        bool opened = false;
        bool locally_initiated = false;
        bool local_fin = false;
        bool remote_fin = false;
        bool reset = false;
        std::deque<vec<std::byte>> received;
        size_t received_offset = 0;
        size_t received_size = 0;
    };

    void queue(frame_header header, std::span<const std::byte> payload = {});
    uint32_t next_stream_id_;
    uint32_t last_remote_id_ = 0;
    role role_;
    uint32_t stream_window_;
    bool closed_ = false;
    std::map<uint32_t, stream_state> streams_;
    std::deque<uint32_t> accepted_;
    std::deque<frame> outbound_;
};

} // namespace ssho::yamux
