#include "stdio_stream.hpp"
#include <boost/corosio/posix_stream_descriptor.hpp>
#include <unistd.h>

namespace ssho {
bool configure_binary_stdio(bool) noexcept { return true; }

struct stdio_stream::impl {
    csio::posix_stream_descriptor input, output;

    explicit impl(csio::io_context &ctx) : input(ctx), output(ctx) {}
};

stdio_stream::~stdio_stream() = default;
csio::io_stream &stdio_stream::input() noexcept { return state_->input; }
csio::io_stream &stdio_stream::output() noexcept { return state_->output; }

stdio_stream::stdio_stream(csio::io_context &context, bool input_only)
    : state_(std::make_unique<impl>(context)) {
    if (auto ec = state_->input.assign(STDIN_FILENO))
        throw std::system_error(ec);
    if (input_only) return;
    if (auto ec = state_->output.assign(STDOUT_FILENO))
        throw std::system_error(ec);
}

void stdio_stream::cancel() noexcept {
    state_->input.cancel();
    state_->output.cancel();
}
} // namespace ssho
