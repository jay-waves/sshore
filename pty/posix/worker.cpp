#include "wire.hpp"
#include <system_error>
#include <cerrno>
#include <filesystem>
#include <llfio/llfio.hpp>
#include <spawn.h>
#include <sys/wait.h>
#include <unistd.h>

using namespace ssho;

namespace pty {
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
} // namespace pty
