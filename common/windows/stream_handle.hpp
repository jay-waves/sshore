#pragma once
#include <boost/corosio/win_stream_handle.hpp>
#include <windows.h>
#include <wil/resource.h>
#include <cstdint>
#include <system_error>

namespace ssho::windows {
// The CRT or launcher owns the original handle. IOCP takes the duplicate.
inline void attach(boost::corosio::win_stream_handle &stream, HANDLE handle, const char *name) {
    wil::unique_handle copy;
    if (!DuplicateHandle(GetCurrentProcess(), handle, GetCurrentProcess(), copy.put(),
                         0, FALSE, DUPLICATE_SAME_ACCESS))
        throw std::system_error(GetLastError(), std::system_category(), name);
    if (auto ec = stream.assign(reinterpret_cast<std::uintptr_t>(copy.get())))
        throw std::system_error(ec, name);
    copy.release();
}
} // namespace ssho::windows
