#include "mount_sftp.hpp"
#include <algorithm>
#include <cerrno>
#include <stdexcept>

namespace ssho {
// Exercise the same worker, authentication and request engine without a kernel mount.
int serve_mount(sftp_mount &remote, std::string) {
    std::vector<entry> items;
    attrs info{};
    if (remote.list("/", items) || remote.stat("/document", info) ||
        remote.stat("/missing", info) != -ENOENT || remote.stat("/missing", info) != -ENOENT)
        throw std::runtime_error("directory lookup failed");
    sftp_file file{};
    if (remote.open("/document", file))
        throw std::runtime_error("open failed");
    constexpr size_t block = 64 * 1024;
    std::vector<char> data(12 * block);
    const auto count = remote.read(file, 0, data.data(), data.size());
    if (count != 10 * block + 23)
        throw std::runtime_error("incorrect EOF: " + std::to_string(count));
    for (int i = 0; i < count; ++i)
        if (data[i] != static_cast<char>(i / block))
            throw std::runtime_error("out-of-order data");
    if (remote.read(file, block - 1, data.data(), 2) != 2 || data[0] != 0 || data[1] != 1)
        throw std::runtime_error("seek after EOF failed");
    remote.close(file);
    return 0;
}
} // namespace ssho
