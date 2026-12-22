#include "wire.hpp"
#include <system_error>
#include <filesystem>
#include <utility>
#include "windows/pipe.hpp"
#include "windows/wsl.hpp"
#include "vsock.hpp"
#include <wil/stl.h>
#include <wil/win32_helpers.h>

using namespace ssho;

namespace pty {
static result<wil::unique_handle> launch_shell(HANDLE input, HANDLE output, HANDLE error) {
    auto module = std::filesystem::path(wil::GetModuleFileNameW<wstr>());
    auto path = module.parent_path() / L"ssho-shell.exe";
    STARTUPINFOW startup{sizeof(startup)};
    startup.dwFlags = STARTF_USESTDHANDLES;
    startup.hStdInput = input;
    startup.hStdOutput = output;
    startup.hStdError = error;
    wil::unique_process_information info;
    wchar_t command[] = L"ssho-shell --stdio-ssh";
    if (!CreateProcessW(path.c_str(), command, nullptr, nullptr, TRUE, CREATE_NO_WINDOW,
                        nullptr, nullptr, &startup, &info))
        return std::unexpected(error_code(GetLastError(), std::system_category()));
    return wil::unique_handle(std::exchange(info.hProcess, nullptr));
}

int over_worker(const worker_route &route, const endpoint &run) {
    auto launched = windows::redirect_stdio([&](HANDLE in, HANDLE out, HANDLE err) {
        if (route.distro.empty()) return launch_shell(in, out, err);
        return wsl::launch(route.distro, route.command + " --vsock", in, out, err);
    });
    if (!launched) throw std::system_error(launched.error(), "launch ssho-shell");
    auto &[process, io] = *launched;
    auto reap = wil::scope_exit([&] {
        io = {};
        if (WaitForSingleObject(process.get(), 10000) == WAIT_TIMEOUT)
            TerminateProcess(process.get(), 1);
    });
    if (route.distro.empty()) return over_pipes(io.read.get(), io.write.get(), run);
    auto socket = vsock::connect_guest(io.read.get());
    if (!socket) throw std::system_error(socket.error(), "connect to WSL shell");
    return run(socket->get());
}
} // namespace pty
