#pragma once

#include <windows.h>
#include <initializer_list>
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

    pipe_pair() {
        THROW_IF_WIN32_BOOL_FALSE(CreatePipe(child.read.put(), parent.write.put(), nullptr, 0));
        THROW_IF_WIN32_BOOL_FALSE(CreatePipe(parent.read.put(), child.write.put(), nullptr, 0));
    }
};

} // namespace ssho::windows
