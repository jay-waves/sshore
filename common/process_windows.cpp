#include "process.hpp"

#include <windows.h>
#include <wil/resource.h>
#include <format>

namespace ssho::process {
namespace {
error_code last_error() { return {static_cast<int>(GetLastError()), std::system_category()}; }
}

result<str> live_identity(u32 pid) {
    wil::unique_handle handle(OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION | SYNCHRONIZE, FALSE, pid));
    if (!handle) return std::unexpected(last_error());

    FILETIME created{}, exited{}, kernel{}, user{};
    if (!GetProcessTimes(handle.get(), &created, &exited, &kernel, &user))
        return std::unexpected(last_error());

    switch (WaitForSingleObject(handle.get(), 0)) {
    case WAIT_TIMEOUT:
        return std::format("{}:{}", created.dwHighDateTime, created.dwLowDateTime);
    case WAIT_FAILED:
        return std::unexpected(last_error());
    default:
        return std::unexpected(std::make_error_code(std::errc::no_such_process));
    }
}

} // namespace ssho::process
