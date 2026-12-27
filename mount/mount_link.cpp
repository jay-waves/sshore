#include "mount_link.hpp"
#include "mount_protocol.hpp"
#include <cerrno>
#include <iostream>
#include <stdexcept>
#include "mount_io.hpp"
#include "ssh_client.hpp"

namespace ssho {
namespace {
bool send_all(ssh_session channel, str_view bytes) {
    while (!bytes.empty()) {
        const auto n = ssh_send(channel, bytes.data(), u32(bytes.size()));
        if (!n && wait_ssh(channel, ssh_pending(channel), 30000)) continue;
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
        bool pending;
        {
            std::lock_guard lock(io);
            if (write_failed)
                throw std::ios_base::failure("Mount reply stream failed");
            int n = ssh_receive(channel, dest + done, size - done);
            if (n > 0) {
                done += u32(n);
                continue;
            }
            if (n == channel_eof) {
                if (done)
                    throw std::ios_base::failure("Incomplete mount frame");
                return false;
            }
            if (n < 0)
                throw std::ios_base::failure("Mount channel disconnected");
            pending = ssh_pending(channel);
        }
        // Wait outside the session lock. A read worker may need to reply before
        // the peer can send another request.
        wait_ssh(channel, pending, 50);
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
    return ssh_finish(channel, announced ? 0 : 1);
}
}
