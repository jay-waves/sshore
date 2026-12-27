#include "mount_process.hpp"
#include "unique_fd.hpp"
#include <sys/socket.h>
#include <sys/wait.h>
#include <stdexcept>

namespace ssho {
void with_export(const std::filesystem::path &executable, str_view scenario, usize count) {
    int pair[2];
    if (socketpair(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0, pair))
        throw std::system_error(errno, std::generic_category());
    unique_fd parent(pair[0]), child(pair[1]);
    const auto pid = fork();
    if (pid < 0)
        throw std::system_error(errno, std::generic_category());
    if (!pid) {
        if (dup2(child.value, STDIN_FILENO) < 0 || dup2(child.value, STDOUT_FILENO) < 0)
            _exit(126);
        execl(executable.c_str(), "ssho-export", ".", scenario.starts_with("watch") ? "--read-only" : nullptr,
              static_cast<char *>(nullptr));
        _exit(127);
    }
    child = {};
    std::exception_ptr failure;
    try {
        if (dup2(parent.value, STDIN_FILENO) < 0 || dup2(parent.value, STDOUT_FILENO) < 0)
            throw std::system_error(errno, std::generic_category());
        benchmark(scenario, count);
    } catch (...) {
        failure = std::current_exception();
    }
    shutdown(parent.value, SHUT_RDWR);
    int status{};
    while (waitpid(pid, &status, 0) < 0)
        if (errno != EINTR)
            throw std::system_error(errno, std::generic_category());
    if (failure)
        std::rethrow_exception(failure);
    if (!WIFEXITED(status) || WEXITSTATUS(status))
        throw std::runtime_error("ssho-export failed");
}
} // namespace ssho
