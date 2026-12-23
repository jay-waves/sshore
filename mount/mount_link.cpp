#include "mount_link.hpp"
#include "mount_protocol.hpp"
#include <cerrno>
#include <iostream>
#include <stdexcept>
#include "mount_io.hpp"

namespace ssho {
namespace {
bool send_all(ssh_channel channel, str_view bytes) {
    while (!bytes.empty()) {
        const auto n = ssh_channel_write(channel, bytes.data(), u32(bytes.size()));
        if (n <= 0 || usize(n) > bytes.size())
            return false;
        bytes.remove_prefix(n);
    }
    return true;
}

bool valid_name(str_view name) {
    return !name.empty() && name.size() <= max_root && !name.contains('\0') &&
           name.find_first_of("\r\n") == name.npos;
}
}

void export_link::read_diagnostics() {
    char buffer[4096];
    for (;;) {
        int n = ssh_channel_read_nonblocking(channel, buffer, sizeof buffer, 1);
        if (n <= 0)
            return;
        std::cerr.write(buffer, n);
    }
}

bool export_link::announce(str_view point) {
    if (!channel || announced || !valid_name(point))
        return false;
    std::cout << "ready " << point << std::endl;
    announced = true;
    return true;
}

bool export_link::read(char *dest, u32 size) {
    if (!channel) {
        if (std::cin.read(dest, size))
            return true;
        if (std::cin.eof() && !std::cin.gcount())
            return false;
        throw std::ios_base::failure("Incomplete mount frame");
    }
    u32 done = 0;
    while (done < size) {
        if (managed && mount_stopped())
            return false;
        socket_t fd;
        {
            std::lock_guard lock(io);
            if (write_failed)
                throw std::ios_base::failure("Mount reply stream failed");
            read_diagnostics();
            int n = ssh_channel_read_nonblocking(channel, dest + done, size - done, 0);
            if (n > 0) {
                done += u32(n);
                continue;
            }
            if (ssh_channel_is_eof(channel)) {
                if (done)
                    throw std::ios_base::failure("Incomplete mount frame");
                return false;
            }
            if (n < 0 && n != SSH_AGAIN)
                throw std::ios_base::failure("Mount channel disconnected");
            fd = ssh_get_fd(ssh_channel_get_session(channel));
        }
        // Wait outside the libssh lock. A read worker may need to reply before
        // the peer can send another request.
        wait_mount_channel(fd);
    }
    return true;
}

void export_link::write(str_view data) {
    std::lock_guard lock(io);
    if (!channel) {
        std::cout.write(data.data(), data.size()).flush();
        return;
    }
    // A failed worker or watcher must not let another reply follow a partial frame.
    if (write_failed || !send_all(channel, data)) {
        write_failed = true;
        throw std::ios_base::failure("Cannot write mount channel");
    }
}

int export_link::finish() {
    if (!channel)
        return 0;
    ssh_channel_send_eof(channel);
    u32 code{};
    if (ssh_channel_get_exit_state(channel, &code, nullptr, nullptr) != SSH_OK)
        return 1;
    read_diagnostics();
    return announced && !code ? 0 : 1;
}
}
