#pragma once

#include "sfs_codec.hpp"

namespace ssho::sfs {
// Replies borrow the receive buffer only for the duration of the callback.
[[noreturn]] inline void invalid_reply(const char *why) { throw std::runtime_error(why); }

struct response : reader<invalid_reply> {
    result kind;
    response(result kind, str_view body) : reader{body}, kind(kind) {}

    metadata attributes() {
        if (number() != snapshot_fields) invalid_reply("invalid shoreFS attributes");
        return read<metadata>();
    }
};

class request {
    str bytes;
public:
    template<class T> requires requires { T::opcode; }
    request(const T &message) {
        const auto size = header_size + wire_size(message);
        if (size > max_frame + prefix_size) throw std::length_error("shoreFS request too large");
        bytes.reserve(size);
        start_frame(bytes, u8(T::opcode));
        encode(bytes, message);
    }
    op code() const { return op(u8(bytes[prefix_size])); }
    usize size() const { return bytes.size(); }
    str_view frame(u32 id) {
        store_uint(bytes.data() + prefix_size + 1, id);
        finish_frame(bytes);
        return bytes;
    }
};

inline request hello(str_view root = {}, bool watch = false, bool compress = true, bool leases = false) {
    return msg::hello{root, u8(u8(watch) | (compress ? 2 : 0) | (leases ? 4 : 0))};
}
inline request lookup_request(lookup mode, str_view target) {
    return msg::lookup{u8(mode), target};
}
inline request open_file(str_view path, u32 flags, u32 mode = 0644, u64 release = 0) {
    return msg::open{flags, mode, path, release};
}
inline request read_at(u64 handle, u64 offset, u32 length) {
    if (length > transfer_block) throw std::length_error("mount read too large");
    return msg::read{handle, offset, length};
}
inline request write_at(u64 handle, u64 offset, str_view data, bool compressed = false) {
    if (data.size() > transfer_block) throw std::length_error("mount write too large");
    return msg::write{handle, offset, {data, compressed}};
}

} // namespace ssho::sfs
