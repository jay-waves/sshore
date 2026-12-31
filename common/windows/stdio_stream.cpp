#include "stdio_stream.hpp"
#include <windows.h>
#include <wil/resource.h>

namespace ssho {
namespace {
// Corosio takes ownership. The original handles still belong to the CRT.
void attach(csio::win_stream_handle &stream, DWORD id) {
    wil::unique_handle copy;
    if (!DuplicateHandle(GetCurrentProcess(), GetStdHandle(id), GetCurrentProcess(), copy.put(),
                         0, FALSE, DUPLICATE_SAME_ACCESS))
        throw std::system_error(GetLastError(), std::system_category());
    if (auto ec = stream.assign(reinterpret_cast<uintptr_t>(copy.get())))
        throw std::system_error(ec, id == STD_INPUT_HANDLE ? "assign overlapped stdin"
                                                          : "assign overlapped stdout");
    copy.release();
}
}

stdio_stream::stdio_stream(csio::io_context &context, bool input_only)
    : input_(context), output_(context) {
    attach(input_, STD_INPUT_HANDLE);
    if (!input_only) attach(output_, STD_OUTPUT_HANDLE);
}
} // namespace ssho
