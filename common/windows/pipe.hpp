#pragma once

#include <windows.h>
#include <initializer_list>
#include <utility>
#include <wil/resource.h>
#include <wil/result.h>

namespace ssho::windows {

// Each endpoint reads from its peer and writes to its peer.
struct pipe_endpoint {
    wil::unique_handle read;
    wil::unique_handle write;

    void enable_inheritance() const {
        for (auto handle : {read.get(), write.get()})
            THROW_IF_WIN32_BOOL_FALSE(SetHandleInformation(handle, HANDLE_FLAG_INHERIT, HANDLE_FLAG_INHERIT));
    }
};

struct pipe_pair {
    pipe_endpoint parent, child;

    explicit pipe_pair(DWORD capacity = 0) {
        THROW_IF_WIN32_BOOL_FALSE(CreatePipe(child.read.put(), parent.write.put(), nullptr, capacity));
        THROW_IF_WIN32_BOOL_FALSE(CreatePipe(parent.read.put(), child.write.put(), nullptr, capacity));
    }
};

// Only the redirected child ends are inheritable. Close them as soon as launch returns.
template<class Launch>
auto redirect_stdio(Launch launch, DWORD capacity = 0) {
    auto [parent, child] = pipe_pair{capacity};
    child.enable_inheritance();
    wil::unique_handle error;
    THROW_IF_WIN32_BOOL_FALSE(DuplicateHandle(GetCurrentProcess(), GetStdHandle(STD_ERROR_HANDLE),
                                             GetCurrentProcess(), error.put(), 0, TRUE, DUPLICATE_SAME_ACCESS));
    auto process = launch(child.read.get(), child.write.get(), error.get());
    return std::pair{std::move(process), std::move(parent)};
}

} // namespace ssho::windows
