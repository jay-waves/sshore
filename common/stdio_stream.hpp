#pragma once

#include "coroutines.hpp"

#include <boost/corosio/io/io_stream.hpp>

namespace ssho {
bool configure_binary_stdio(bool input = true) noexcept;

class stdio_stream final {
    struct impl;
    box<impl> state_;
    csio::io_stream &input() noexcept;
    csio::io_stream &output() noexcept;

public:
    explicit stdio_stream(csio::io_context &, bool input_only = false);
    ~stdio_stream();

    auto read_some(const auto &buffers) { return input().read_some(buffers); }
    auto write_some(const auto &buffers) { return output().write_some(buffers); }
    void cancel() noexcept;
};
} // namespace ssho
