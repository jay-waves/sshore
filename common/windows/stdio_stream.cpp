#include "stdio_stream.hpp"
#include "stream_handle.hpp"

namespace ssho {
stdio_stream::stdio_stream(csio::io_context &context, bool input_only)
    : input_(context), output_(context) {
    windows::attach(input_, GetStdHandle(STD_INPUT_HANDLE), "assign overlapped stdin");
    if (!input_only)
        windows::attach(output_, GetStdHandle(STD_OUTPUT_HANDLE), "assign overlapped stdout");
}
} // namespace ssho
