#pragma once

#include "session.hpp"
#ifdef _WIN32
#include <winsock2.h>
#include <windows.h>
#else
#include <sys/socket.h>
#endif
#include <libssh/libssh.h>
#include <functional>
#include <boost/corosio/io_context.hpp>
#include <boost/corosio/local_stream_socket.hpp>

namespace pty {
using endpoint = std::function<int(socket_t)>;
#ifdef _WIN32
using pipe_end = HANDLE;
int account_stream(ssh_session ssh, int port);
int relay_stdio(socket_t fd);
#else
using pipe_end = int;
#endif

struct socket_pair {
    boost::corosio::io_context context;
    boost::corosio::local_stream_socket local{context}, relay{context};
    socket_pair();
};

int over_pipes(pipe_end input, pipe_end output, const endpoint &run);
struct worker_route {
    ssho::str distro, command;
    bool no_login{}, no_profile{};
};
int over_worker(const worker_route &route, const endpoint &run);
ssho::str key_path(ssho::str_view file);
enum class worker_auth { pinned, vsock_service };
ssho::result<wait_result> channel_exit(ssh_channel channel);
int connect_worker(socket_t fd, worker_auth auth, const ssho::str &identity, const ssho::str &peer,
                   const std::function<int(ssh_session)> &run);
} // namespace pty
