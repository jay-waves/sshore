#pragma once

#include <wslapi.h>
#include <fcntl.h>
#include <io.h>
#include <memory>
#include <string>
#include <system_error>

namespace ssho {

// WslLaunch takes the distribution separately. Only a validated executable
// path and a parsed IPv4 address enter the guest shell command.
class wsl_tunnel final {
    struct pipe {
        int fd[2];
        pipe() {
            if (_pipe(fd, 65536, _O_BINARY | _O_NOINHERIT))
                throw std::system_error(errno, std::generic_category(), "WSL pipe");
        }
        pipe(const pipe &) = delete;
        void close(int end) {
            if (fd[end] >= 0)
                _close(fd[end]);
            fd[end] = -1;
        }
        ~pipe() {
            close(0);
            close(1);
        }
        HANDLE handle(int end) const {
            return reinterpret_cast<HANDLE>(_get_osfhandle(fd[end]));
        }
    };

    pipe requests_, replies_;
    std::unique_ptr<void, decltype(&CloseHandle)> process_{nullptr, CloseHandle};

public:
    wsl_tunnel(const std::string &name, const std::string &worker,
               const std::string &target, const std::string &protocol) {
        if (worker.front() != '/' || worker.find('\\') != std::string::npos)
            throw std::invalid_argument("Expected an absolute Linux worker path");
        const int size = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, name.c_str(), -1, nullptr, 0);
        if (!size)
            throw std::invalid_argument("Invalid WSL distribution name");
        std::wstring distro(size, 0);
        MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, name.c_str(), -1, distro.data(), size);
        const auto command = worker + " --stdio --ready --target-host " + target +
                             " --protocol " + protocol;
        static const std::unique_ptr<HINSTANCE__, decltype(&FreeLibrary)> api(
            LoadLibraryExW(L"wslapi.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32), FreeLibrary);
        const auto launch = api ? reinterpret_cast<decltype(&WslLaunch)>(
                                      GetProcAddress(api.get(), "WslLaunch")) : nullptr;
        if (!launch)
            throw std::runtime_error("WslLaunch unavailable");
        // WslLaunch passes these ends to its relay child. Keep the parent
        // ends non-inheritable so the guest sees EOF when the client exits.
        if (!SetHandleInformation(requests_.handle(0), HANDLE_FLAG_INHERIT, HANDLE_FLAG_INHERIT) ||
            !SetHandleInformation(replies_.handle(1), HANDLE_FLAG_INHERIT, HANDLE_FLAG_INHERIT))
            throw std::system_error(GetLastError(), std::system_category(), "WSL pipe inheritance");
        HANDLE child = nullptr;
        const auto result = launch(distro.c_str(), std::wstring(command.begin(), command.end()).c_str(),
                                   FALSE, requests_.handle(0), replies_.handle(1),
                                   GetStdHandle(STD_ERROR_HANDLE), &child);
        if (FAILED(result))
            throw std::system_error(result, std::system_category(), "WslLaunch");
        process_.reset(child);
        requests_.close(0);
        replies_.close(1);
        char ready;
        if (_read(input(), &ready, 1) != 1 || ready != 'R')
            throw std::runtime_error("WSL tunnel failed to start: " + worker);
    }

    ~wsl_tunnel() {
        requests_.close(1);
        replies_.close(0);
        if (WaitForSingleObject(process_.get(), 2000) == WAIT_TIMEOUT)
            TerminateProcess(process_.get(), 1);
    }

    void check_exit() const {
        DWORD code;
        if (GetExitCodeProcess(process_.get(), &code) && code != STILL_ACTIVE && code != 0)
            throw std::runtime_error("WSL worker exited with code " + std::to_string(code));
    }

    int input() const { return replies_.fd[0]; }
    int output() const { return requests_.fd[1]; }
};

} // namespace ssho
