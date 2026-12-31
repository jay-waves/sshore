#include "stdio_stream.hpp"
#include <boost/corosio/win_stream_handle.hpp>
#include "stream_handle.hpp"
#include <io.h>
#include <fcntl.h>

namespace ssho {
bool configure_binary_stdio(bool input) noexcept {
    return (!input || _setmode(0, _O_BINARY) != -1) && _setmode(1, _O_BINARY) != -1;
}

struct stdio_stream::impl {
    csio::win_stream_handle input, output;

    explicit impl(csio::io_context &ctx) : input(ctx), output(ctx) {}
};

stdio_stream::~stdio_stream() = default;
csio::io_stream &stdio_stream::input() noexcept { return state_->input; }
csio::io_stream &stdio_stream::output() noexcept { return state_->output; }

stdio_stream::stdio_stream(csio::io_context &context, bool input_only)
    : state_(std::make_unique<impl>(context)) {
    windows::attach(state_->input, GetStdHandle(STD_INPUT_HANDLE), "assign overlapped stdin");
    if (!input_only)
        windows::attach(state_->output, GetStdHandle(STD_OUTPUT_HANDLE), "assign overlapped stdout");
}

void stdio_stream::cancel() noexcept {
    state_->input.cancel();
    state_->output.cancel();
}
} // namespace ssho
