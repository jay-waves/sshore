#include "mount_process.hpp"
#include "windows/pipe.hpp"
#include <stdexcept>

namespace ssho {
void with_export(const std::filesystem::path &executable, const export_options &options, const std::function<void()> &run) {
    auto child = windows::redirect_stdio(windows::child_io::overlapped, [&](HANDLE in, HANDLE out, HANDLE err) -> expected<wil::unique_handle> {
        STARTUPINFOW startup{sizeof(startup)};
        startup.dwFlags = STARTF_USESTDHANDLES;
        startup.hStdInput = in;
        startup.hStdOutput = out;
        startup.hStdError = err;
        PROCESS_INFORMATION process{};
        std::wstring args = L"ssho-export \"" + options.root.native() + L"\"";
        if (options.filter) args += L" --exclude-mount-tree";
        if (options.readonly)
            args += L" --read-only";
        if (!CreateProcessW(executable.c_str(), args.data(), nullptr, nullptr, TRUE, CREATE_NO_WINDOW,
                            nullptr, nullptr, &startup, &process))
            return std::unexpected(error_code(GetLastError(), std::system_category()));
        CloseHandle(process.hThread);
        return wil::unique_handle(process.hProcess);
    });
    if (!child)
        throw std::system_error(child.error());
    auto &[process, pipes] = *child;
    auto finish = wil::scope_exit([&] {
        pipes.write.reset();
        pipes.read.reset();
        if (WaitForSingleObject(process.get(), 5000) == WAIT_TIMEOUT)
            TerminateProcess(process.get(), 1);
    });
    if (!SetStdHandle(STD_INPUT_HANDLE, pipes.read.get()) ||
        !SetStdHandle(STD_OUTPUT_HANDLE, pipes.write.get()))
        throw std::system_error(GetLastError(), std::system_category());
    run();
    finish.reset();
    DWORD code{};
    if (!GetExitCodeProcess(process.get(), &code) || code)
        throw std::runtime_error("ssho-export failed");
}
} // namespace ssho
