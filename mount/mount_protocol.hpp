#pragma once

#include <cstdint>
#include <cstddef>
#include <string>
#include <string_view>

namespace ssho {

// Binary control body: version, type, flags, codec, then four uint32-length
// fields (account, home, peer metadata, error), all integers big endian.
// The existing four-byte outer control-frame length remains unchanged.
struct mount_request {
    bool read_only = false;
    bool snappy = false;
    std::string peer_metadata;
};

struct mount_ready {
    std::string account;
    std::string home_directory;
    bool windows_paths = false;
    bool snappy = false;
};

class mount_carrier {
public:
    virtual ~mount_carrier() = default;
    virtual bool read_exact(void *data, size_t size) = 0;
    virtual bool write_all(const void *data, size_t size) = 0;
};

bool serve_mount_handshake(mount_carrier &, const mount_ready &, mount_request &);
bool open_mount_handshake(mount_carrier &, const mount_request &, mount_ready &);

} // namespace ssho
