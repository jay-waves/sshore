#pragma once

#include "coroutines.hpp"

#ifdef _WIN32
#include <io.h>
#include <fcntl.h>
#include <boost/corosio/win_stream_handle.hpp>
#else
#include <boost/corosio/posix_stream_descriptor.hpp>
#include <unistd.h>
#endif

namespace ssho {

inline bool configure_binary_stdio([[maybe_unused]] bool input = true) noexcept {
#ifdef _WIN32
    return (!input || _setmode(0, _O_BINARY) != -1) && _setmode(1, _O_BINARY) != -1;
#else
    return true;
#endif
}

class stdio_stream final {
#ifdef _WIN32
    csio::win_stream_handle input_, output_;
#else
    csio::posix_stream_descriptor input_, output_;
#endif

public:
#ifdef _WIN32
    explicit stdio_stream(csio::io_context &, bool input_only = false);
#else
    explicit stdio_stream(csio::io_context &context, bool input_only = false)
        : input_(context), output_(context) {
        if (auto ec = input_.assign(STDIN_FILENO))
            throw std::system_error(ec);
        if (input_only) return;
        if (auto ec = output_.assign(STDOUT_FILENO))
            throw std::system_error(ec);
    }
#endif

    auto read_some(const auto &buffers) { return input_.read_some(buffers); }
    auto write_some(const auto &buffers) { return output_.write_some(buffers); }

    void cancel() noexcept {
        input_.cancel();
        output_.cancel();
    }
};

} // namespace ssho
