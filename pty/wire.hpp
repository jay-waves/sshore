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
struct socket_pair;
using endpoint = std::function<int(socket_pair &)>;
#ifdef _WIN32
using pipe_end = HANDLE;
#else
using pipe_end = int;
#endif

struct socket_pair {
    boost::corosio::io_context context;
    boost::corosio::local_stream_socket local{context}, relay{context};
    socket_pair();
};

int over_pipes(pipe_end input, pipe_end output, const endpoint &run);
ssho::str key_path(ssho::str_view file);
} // namespace pty
