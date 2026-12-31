#pragma once
#include "../try.hpp"

#include "../types.hpp"
#include <windows.h>
#include <utility>
#include <objbase.h>
#include <wil/resource.h>

namespace ssho::windows {

// Each endpoint reads from its peer and writes to its peer.
struct pipe_endpoint {
    wil::unique_hfile read;
    wil::unique_hfile write;
};

struct pipe_pair {
    pipe_endpoint parent, child;
};

// Keep the WSL child synchronous. Native workers can use IOCP on both ends.
enum class child_io { synchronous, overlapped };

inline expected<void> pipe_channel(wil::unique_hfile &reader, wil::unique_hfile &writer,
                                   DWORD read_flags, DWORD write_flags) {
    GUID id{};
    if (FAILED(CoCreateGuid(&id))) return unexpected_error(std::errc::io_error);
    wchar_t suffix[39];
    StringFromGUID2(id, suffix, 39);
    const auto name = wstr(LR"(\\.\pipe\ssho-)") + suffix;
    reader.reset(CreateNamedPipeW(name.c_str(), PIPE_ACCESS_INBOUND | FILE_FLAG_FIRST_PIPE_INSTANCE |
                                  read_flags, PIPE_TYPE_BYTE | PIPE_REJECT_REMOTE_CLIENTS,
                                  1, 65536, 65536, 0, nullptr));
    if (!reader) {
        return std::unexpected(error_code(GetLastError(), std::system_category()));
    }
    writer.reset(CreateFileW(name.c_str(), GENERIC_WRITE, 0, nullptr, OPEN_EXISTING, write_flags, nullptr));
    if (!writer) {
        return std::unexpected(error_code(GetLastError(), std::system_category()));
    }
    return {};
}

inline expected<pipe_pair> make_pipe_pair(child_io mode) {
    pipe_pair pipes;
    const DWORD child = mode == child_io::overlapped ? FILE_FLAG_OVERLAPPED : 0;
    TRY(pipe_channel(pipes.child.read, pipes.parent.write, child, FILE_FLAG_OVERLAPPED));
    TRY(pipe_channel(pipes.parent.read, pipes.child.write, FILE_FLAG_OVERLAPPED, child));
    return pipes;
}

// Only the redirected child ends are inheritable. Close them as soon as launch returns.
template<class Launch>
expected<std::pair<wil::unique_handle, pipe_endpoint>> redirect_stdio(child_io mode, Launch launch) {
    TRY_VALUE(pipes, make_pipe_pair(mode));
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
