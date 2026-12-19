#include "mount_link.hpp"
#include "mount_protocol.hpp"
#include "byte_order.hpp"
#include <cerrno>
#include <utility>
#include <iostream>
#include <stdexcept>
#ifdef _WIN32
#include <winsock2.h>
#include <windows.h>
#else
#include <poll.h>
#include <unistd.h>
#endif

#include <libssh/libssh.h>

namespace ssho {
namespace {
void send_all(ssh_channel channel, str_view bytes) {
    while (!bytes.empty()) {
        const auto n = ssh_channel_write(channel, bytes.data(), u32(bytes.size()));
        if (n <= 0)
            throw std::ios_base::failure("Cannot write mount channel");
        bytes.remove_prefix(n);
    }
}

bool valid_name(str_view name) {
    return !name.empty() && name.size() <= max_root && !name.contains('\0') &&
           name.find_first_of("\r\n") == name.npos;
}
}

void mount_request::send(ssh_channel channel) const {
    if (!valid_name(name))
        throw std::invalid_argument("Invalid mount operand");
    str header(9, 0);
    store_uint(header.data(), mount_magic);
    header[4] = char(read_only | (stats << 1));
    store_uint(header.data() + 5, u32(name.size()));
    header += name;
    send_all(channel, header);
}

mount_request mount_request::receive() {
    char header[9];
    if (!std::cin.read(header, sizeof header) || load_uint<u32>(header) != mount_magic ||
        u8(header[4]) > 3 || load_uint<u32>(header + 5) > max_root)
        throw std::runtime_error("Invalid ssho mount greeting");
    str name(load_uint<u32>(header + 5), 0);
    if (!std::cin.read(name.data(), name.size()) || !valid_name(name))
        throw std::runtime_error("Invalid mount operand");
    return {std::move(name), bool(header[4] & 1), bool(header[4] & 2)};
}

bool mount_stopped() {
#ifdef _WIN32
    DWORD available{};
    return !PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE), nullptr, 0, nullptr, &available, nullptr)
           || available != 0;
#else
    pollfd input{STDIN_FILENO, POLLIN, 0};
    return poll(&input, 1, 0) > 0;
#endif
}

void export_link::read_diagnostics() {
    char buffer[4096];
    for (;;) {
        int n = ssh_channel_read_nonblocking(channel, buffer, sizeof buffer, 1);
        if (n <= 0)
            return;
        diagnostic.append(buffer, n);
        while (true) {
            auto end = diagnostic.find('\n');
            if (end == str::npos)
                break;
            auto line = diagnostic.substr(0, end);
            diagnostic.erase(0, end + 1);
            if (line.ends_with('\r'))
                line.pop_back();
            if (!announced && line.starts_with("ready ") && valid_name(str_view(line).substr(6))) {
                std::cout << line << std::endl;
                announced = true;
            } else {
                std::cerr << line << '\n';
            }
        }
        if (diagnostic.size() > 8192)
            throw std::runtime_error("Oversized mount diagnostic");
    }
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
#ifdef _WIN32
        WSAPOLLFD input{fd, POLLRDNORM, 0};
        if (WSAPoll(&input, 1, 50) == SOCKET_ERROR)
#else
        pollfd input{fd, POLLIN, 0};
        if (poll(&input, 1, 50) < 0 && errno != EINTR)
#endif
            throw std::ios_base::failure("Cannot poll mount channel");
    }
    return true;
}

void export_link::write(str_view data) {
    std::lock_guard lock(io);
    if (channel)
        send_all(channel, data);
    else
        std::cout.write(data.data(), data.size()).flush();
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
