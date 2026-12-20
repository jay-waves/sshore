#include "wire.hpp"
#include <filesystem>
#include <utility>
#include <stdexcept>
#include <system_error>
#ifdef _WIN32
#include <wil/resource.h>
#else
#include <llfio/llfio.hpp>
#include <spawn.h>
#include <sys/wait.h>
#include <unistd.h>
#endif

using namespace ssho;

namespace pty {
int connect_worker(socket_t fd, const str &identity, const str &peer,
                   const std::function<int(ssh_session)> &run) {
    if (ssh_init() != SSH_OK) throw std::runtime_error("SSH initialization failed");
    auto cleanup = [](ssh_session ssh) { ssh_disconnect(ssh); ssh_free(ssh); };
    box<ssh_session_struct, decltype(cleanup)> client(ssh_new(), cleanup);
    auto ssh = client.get();
    constexpr bool config = false;
    constexpr long timeout = 30;
    if (!ssh || ssh_options_set(ssh, SSH_OPTIONS_PROCESS_CONFIG, &config) != SSH_OK ||
        ssh_options_set(ssh, SSH_OPTIONS_HOST, "ssho-shell") != SSH_OK ||
        ssh_options_set(ssh, SSH_OPTIONS_USER, "ssho") != SSH_OK ||
        ssh_options_set(ssh, SSH_OPTIONS_TIMEOUT, &timeout) != SSH_OK ||
        ssh_options_set(ssh, SSH_OPTIONS_FD, &fd) != SSH_OK || ssh_connect(ssh) != SSH_OK)
        throw std::runtime_error("worker SSH handshake failed");
    using key = box<ssh_key_struct, decltype(&ssh_key_free)>;
    key expected(nullptr, ssh_key_free), host(nullptr, ssh_key_free), user(nullptr, ssh_key_free);
    if (ssh_pki_import_pubkey_file(peer.c_str(), std::out_ptr(expected)) != SSH_OK ||
        ssh_get_server_publickey(ssh, std::out_ptr(host)) != SSH_OK ||
        ssh_key_cmp(expected.get(), host.get(), SSH_KEY_CMP_PUBLIC))
        throw std::runtime_error("worker host key missing or mismatched");
    if (ssh_pki_import_privkey_file(identity.c_str(), nullptr, nullptr, nullptr, std::out_ptr(user)) != SSH_OK ||
        ssh_userauth_publickey(ssh, nullptr, user.get()) != SSH_AUTH_SUCCESS)
        throw std::runtime_error("worker authentication failed");
    return run(ssh);
}

#ifdef _WIN32
namespace {
wstr widen(str_view text) {
    auto length = static_cast<int>(text.size());
    int n = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, text.data(), length, nullptr, 0);
    if (!n) throw std::system_error(GetLastError(), std::system_category());
    wstr result(n, 0);
    MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, text.data(), length, result.data(), n);
    return result;
}
}

int over_worker(const worker_route &route, const endpoint &run) {
    SECURITY_ATTRIBUTES sa{sizeof(sa), nullptr, TRUE};
    wil::unique_handle input, output, child_in, child_out, child_error, process;
    if (!CreatePipe(child_in.put(), input.put(), &sa, 0) ||
        !CreatePipe(output.put(), child_out.put(), &sa, 0) ||
        !SetHandleInformation(input.get(), HANDLE_FLAG_INHERIT, 0) ||
        !SetHandleInformation(output.get(), HANDLE_FLAG_INHERIT, 0) ||
        !DuplicateHandle(GetCurrentProcess(), GetStdHandle(STD_ERROR_HANDLE), GetCurrentProcess(),
                         child_error.put(), 0, TRUE, DUPLICATE_SAME_ACCESS))
        throw std::system_error(GetLastError(), std::system_category());
    if (route.distro.empty()) {
        wstr module(32768, 0);
        auto n = GetModuleFileNameW(nullptr, module.data(), static_cast<DWORD>(module.size()));
        if (!n) throw std::system_error(GetLastError(), std::system_category());
        module.resize(n);
        auto path = std::filesystem::path(module).parent_path() / L"ssho-shell.exe";
        STARTUPINFOW startup{sizeof(startup)};
        startup.dwFlags = STARTF_USESTDHANDLES;
        startup.hStdInput = child_in.get();
        startup.hStdOutput = child_out.get();
        startup.hStdError = child_error.get();
        wil::unique_process_information info;
        if (!CreateProcessW(path.c_str(), nullptr, nullptr, nullptr, TRUE, CREATE_NO_WINDOW,
                            nullptr, nullptr, &startup, info.put()))
            throw std::system_error(GetLastError(), std::system_category());
        process.reset(std::exchange(info.hProcess, nullptr));
    } else {
        using launch_fn = HRESULT(WINAPI *)(PCWSTR, PCWSTR, BOOL, HANDLE, HANDLE, HANDLE, HANDLE *);
        wil::unique_hmodule lib(LoadLibraryExW(L"wslapi.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32));
        auto launch = lib ? reinterpret_cast<launch_fn>(GetProcAddress(lib.get(), "WslLaunch")) : nullptr;
        if (!launch) throw std::runtime_error("WslLaunch unavailable");
        auto hr = launch(widen(route.distro).c_str(), widen(route.command).c_str(), FALSE, child_in.get(),
                         child_out.get(), child_error.get(), process.put());
        if (FAILED(hr)) throw std::system_error(hr, std::system_category());
    }
    child_in.reset();
    child_out.reset();
    child_error.reset();
    auto reap = wil::scope_exit([&] {
        input.reset();
        output.reset();
        WaitForSingleObject(process.get(), INFINITE);
    });
    return over_pipes(output.get(), input.get(), run);
}
#else
int over_worker(const worker_route &route, const endpoint &run) {
    socket_pair sockets;
    posix_spawn_file_actions_t actions;
    auto check = [](int rc) { if (rc) throw std::system_error(rc, std::generic_category()); };
    check(posix_spawn_file_actions_init(&actions));
    struct cleanup {
        posix_spawn_file_actions_t &actions;
        ~cleanup() { posix_spawn_file_actions_destroy(&actions); }
    } cleanup{actions};
    check(posix_spawn_file_actions_adddup2(&actions, sockets.relay.native_handle(), STDIN_FILENO));
    check(posix_spawn_file_actions_adddup2(&actions, sockets.relay.native_handle(), STDOUT_FILENO));
    namespace io = LLFIO_V2_NAMESPACE;
    auto exe = io::path_handle::path({}, "/proc/self/exe").value();
    auto path = exe.current_path().value().parent_path() / "ssho-shell";
    vec<str> args{path.string()};
    if (route.no_profile) args.emplace_back("--no-profile");
    if (route.no_login) args.emplace_back("--no-login");
    vec<char *> argv;
    for (auto &arg : args) argv.push_back(arg.data());
    argv.push_back(nullptr);
    pid_t pid;
    check(posix_spawn(&pid, path.c_str(), &actions, nullptr, argv.data(), environ));
    sockets.relay.close();
    struct reap {
        pid_t pid;
        int fd;
        ~reap() {
            ::shutdown(fd, SHUT_RDWR);
            while (::waitpid(pid, nullptr, 0) < 0 && errno == EINTR) {}
        }
    } reap{pid, sockets.local.native_handle()};
    return run(sockets.local.native_handle());
}
#endif
} // namespace pty
