#pragma once

#include "coroutines.hpp"

#ifdef _WIN32
#include <io.h>
#include <fcntl.h>
#include <boost/capy/buffers.hpp>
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

#ifdef _WIN32
class stdio_stream final {
    struct endpoint;
    std::unique_ptr<endpoint> input_, output_;

    template<class Buffer>
    static Buffer first(const auto &buffers) {
        auto it = capy::buffer_sequence_begin(buffers);
        const auto end = capy::buffer_sequence_end(buffers);
        for (; it != end; ++it)
            if (Buffer(*it).size()) return Buffer(*it);
        return {};
    }

public:
    explicit stdio_stream(csio::io_context &, bool input_only = false);
    ~stdio_stream();

    task<results<usize>> read_some(capy::mutable_buffer buffer);
    task<results<usize>> write_some(capy::const_buffer buffer);

    template<capy::MutableBufferSequence Buffers>
    auto read_some(const Buffers &buffers) { return read_some(first<capy::mutable_buffer>(buffers)); }

    template<capy::ConstBufferSequence Buffers>
    auto write_some(const Buffers &buffers) { return write_some(first<capy::const_buffer>(buffers)); }

    void cancel() noexcept;
};
#else
class stdio_stream final {
    csio::posix_stream_descriptor input_, output_;

public:
    explicit stdio_stream(csio::io_context &context, bool input_only = false)
        : input_(context), output_(context) {
        if (auto ec = input_.assign(STDIN_FILENO))
            throw std::system_error(ec);
        if (input_only) return;
        if (auto ec = output_.assign(STDOUT_FILENO))
            throw std::system_error(ec);
    }

    auto read_some(const auto &buffers) { return input_.read_some(buffers); }
    auto write_some(const auto &buffers) { return output_.write_some(buffers); }

    void cancel() noexcept {
        input_.cancel();
        output_.cancel();
    }
};
#endif

} // namespace ssho
