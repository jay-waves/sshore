#include "mount_link.hpp"
#include "mount_protocol.hpp"
#include <boost/capy/cond.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <iostream>
#ifndef _WIN32
#include <boost/corosio/posix_stream_descriptor.hpp>
#include <unistd.h>
#endif

namespace ssho {
export_link::export_link(csio::io_context &ctx, bool input_only) : context(ctx) {
#ifdef _WIN32
    pipes.emplace();
    input = capy::any_read_stream(&*pipes);
    if (!input_only) output = capy::any_write_stream(&*pipes);
#else
    auto attach = [&](int fd) {
        csio::posix_stream_descriptor stream(ctx);
        if (auto ec = stream.assign(fd)) throw std::system_error(ec);
        return stream;
    };
    input = capy::any_read_stream(attach(STDIN_FILENO));
    if (!input_only) output = capy::any_write_stream(attach(STDOUT_FILENO));
#endif
}

bool export_link::announce(str_view point) {
    if (!channel || announced || point.empty() || point.size() > max_root ||
        point.contains('\0') || point.find_first_of("\r\n") != point.npos)
        return false;
    std::cout << "ready " << point << std::endl;
    announced = true;
    return true;
}

task<bool> export_link::read(char *dest, usize size) {
    // A single pipe read often holds the prefix and an entire request batch.
    // Large WRITE bodies go directly into the caller's packet.
    if (pending.empty() && size < buffer.size()) {
        auto [ec, n] = co_await input.read_some(capy::mutable_buffer(buffer.data(), buffer.size()));
        if (ec == capy::cond::eof && !n) co_return false;
        if (ec || !n) throw std::ios_base::failure("Cannot read mount frame");
        pending = {buffer.data(), n};
    }
    const auto copied = pending.copy(dest, size);
    pending.remove_prefix(copied);
    if (copied < size) {
        auto [ec, n] = co_await capy::read(input, capy::mutable_buffer(dest + copied, size - copied));
        if (ec || copied + n != size) throw std::ios_base::failure("Incomplete mount frame");
    }
    co_return true;
}

task<void> export_link::write(str_view data) {
    auto [error] = co_await writer.lock();
    if (error) throw std::system_error(error);
    capy::async_mutex::lock_guard lock(&writer);
    if (write_failed) throw std::ios_base::failure("Mount output closed");
    // Never append another frame after a partial write, even during cancellation.
    write_failed = true;
    auto [ec, n] = co_await capy::write(output, capy::const_buffer(data.data(), data.size()));
    if (ec || n != data.size()) throw std::ios_base::failure("Cannot write mount frame");
    write_failed = false;
}

int export_link::finish() {
    return channel ? channel->finish(announced ? 0 : 1) : 0;
}
}
