#pragma once

#include "ssh_channel_stream.hpp"
#include <boost/capy/ex/async_mutex.hpp>
#include <boost/capy/io/any_read_stream.hpp>
#include <boost/capy/io/any_write_stream.hpp>
#ifdef _WIN32
#include "stdio_stream.hpp"
#endif

namespace ssho {
// The session executor owns both directions, including reverse SSH.
class export_link {
    opt<ssh_channel_stream> channel;
#ifdef _WIN32
    opt<stdio_stream> pipes;
#endif
    capy::any_read_stream input;
    capy::any_write_stream output;
    arr<char, 4096> buffer;
    str_view pending;
    capy::async_mutex writer;
    bool announced{}, write_failed{};

public:
    csio::io_context &context;
    explicit export_link(csio::io_context &, bool input_only = false);
    export_link(csio::io_context &ctx, csio::tcp_socket &socket, ssh_session ssh)
        : channel(std::in_place, socket, ssh), input(&*channel), output(&*channel), context(ctx) {}
    task<bool> read(char *, usize);
    task<void> write(str_view);
    bool announce(str_view point);
    int finish();
};
}
