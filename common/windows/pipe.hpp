#pragma once
#include "../try.hpp"

#include "../types.hpp"
#include <windows.h>
#include <utility>
#include <wil/resource.h>

namespace ssho::windows {

// Each endpoint reads from its peer and writes to its peer.
struct pipe_endpoint {
    wil::unique_handle read;
    wil::unique_handle write;
};

struct pipe_pair {
    pipe_endpoint parent, child;
};

inline expected<pipe_pair> make_pipe_pair() {
    pipe_pair pipes;
    if (!CreatePipe(pipes.child.read.put(), pipes.parent.write.put(), nullptr, 0) ||
        !CreatePipe(pipes.parent.read.put(), pipes.child.write.put(), nullptr, 0))
        return std::unexpected(error_code(GetLastError(), std::system_category()));
    return pipes;
}

// Only the redirected child ends are inheritable. Close them as soon as launch returns.
template<class Launch>
expected<std::pair<wil::unique_handle, pipe_endpoint>> redirect_stdio(Launch launch) {
    TRY_VALUE(pipes, make_pipe_pair());
    auto &[parent, child] = pipes;
    wil::unique_handle error;
    if (!SetHandleInformation(child.read.get(), HANDLE_FLAG_INHERIT, HANDLE_FLAG_INHERIT) ||
        !SetHandleInformation(child.write.get(), HANDLE_FLAG_INHERIT, HANDLE_FLAG_INHERIT) ||
        !DuplicateHandle(GetCurrentProcess(), GetStdHandle(STD_ERROR_HANDLE), GetCurrentProcess(),
                         error.put(), 0, TRUE, DUPLICATE_SAME_ACCESS))
        return std::unexpected(error_code(GetLastError(), std::system_category()));
    TRY_VALUE(process, launch(child.read.get(), child.write.get(), error.get()));
    return std::pair{std::move(process), std::move(parent)};
}

} // namespace ssho::windows
