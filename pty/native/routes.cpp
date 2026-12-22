#include "wire.hpp"
#include <array>
#include <filesystem>
#include <utility>
#include <stdexcept>
#include <system_error>
#ifdef _WIN32
#include "windows/pipe.hpp"
#include "windows/wsl.hpp"
#include "vsock.hpp"
#include <wil/stl.h>
#include <wil/win32_helpers.h>
#else
#include <llfio/llfio.hpp>
#include <spawn.h>
#include <sys/wait.h>
#include <unistd.h>
#endif

using namespace ssho;

namespace pty {
int connect_worker(socket_t fd, worker_auth auth, const str &identity, const str &peer,
                   const std::function<int(ssh_session)> &run) {
    if (ssh_init() != SSH_OK) throw std::runtime_error("SSH initialization failed");
    using key = box<ssh_key_struct, decltype(&ssh_key_free)>;
    key expected(nullptr, ssh_key_free), host(nullptr, ssh_key_free), user(nullptr, ssh_key_free);
    if (auth == worker_auth::vsock_service) {
        // The authenticated VSOCK service exchanges one-time Ed25519 keys.
        std::array<char, 69> remote{};
        key pub(nullptr, ssh_key_free);
        box<char, decltype(&ssh_string_free_char)> text(nullptr, ssh_string_free_char);
        for (int pos = 0; pos < 68;) {
            int n = recv(fd, remote.data() + pos, 68 - pos, 0);
            if (n <= 0) throw std::runtime_error("cannot receive WSL host key");
            pos += n;
        }
        if (ssh_pki_import_pubkey_base64(remote.data(), SSH_KEYTYPE_ED25519, std::out_ptr(expected)) != SSH_OK ||
            ssh_pki_generate_key(SSH_KEYTYPE_ED25519, 0, std::out_ptr(user)) != SSH_OK ||
            ssh_pki_export_privkey_to_pubkey(user.get(), std::out_ptr(pub)) != SSH_OK ||
            ssh_pki_export_pubkey_base64(pub.get(), std::out_ptr(text)) != SSH_OK ||
            str_view(text.get()).size() != 68)
            throw std::runtime_error("cannot exchange WSL service keys");
        for (int pos = 0; pos < 68;) {
            int n = send(fd, text.get() + pos, 68 - pos, 0);
            if (n <= 0) throw std::runtime_error("cannot send WSL client key");
            pos += n;
        }
    } else {
        if (ssh_pki_import_pubkey_file(peer.c_str(), std::out_ptr(expected)) != SSH_OK)
            throw std::runtime_error("cannot read pinned worker public key");
        if (ssh_pki_import_privkey_file(identity.c_str(), nullptr, nullptr, nullptr, std::out_ptr(user)) != SSH_OK)
            throw std::runtime_error("cannot read worker client identity");
    }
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
    if (ssh_get_server_publickey(ssh, std::out_ptr(host)) != SSH_OK)
        throw std::runtime_error("worker supplied no host key");
    if (ssh_key_cmp(expected.get(), host.get(), SSH_KEY_CMP_PUBLIC))
        throw std::runtime_error("worker host key mismatch");
    if (ssh_userauth_publickey(ssh, nullptr, user.get()) != SSH_AUTH_SUCCESS)
        throw std::runtime_error("worker authentication failed");
    return run(ssh);
}

#ifdef _WIN32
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
    vec<str> args{path.string(), "--stdio-ssh"};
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
