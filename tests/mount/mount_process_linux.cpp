#include "mount_process.hpp"
#include "unique_fd.hpp"
#include <sys/resource.h>
#include <cstdio>
#include <sys/socket.h>
#include <sys/wait.h>
#include <stdexcept>

namespace ssho {
void with_export(const std::filesystem::path &executable, const export_options &options, const std::function<void()> &run) {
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
        execl(executable.c_str(), "ssho-export", options.root.c_str(), options.readonly ? "--read-only" : nullptr,
              static_cast<char *>(nullptr));
        _exit(127);
    }
    child = {};
    std::exception_ptr failure;
    try {
        if (dup2(parent.value, STDIN_FILENO) < 0 || dup2(parent.value, STDOUT_FILENO) < 0)
            throw std::system_error(errno, std::generic_category());
        run();
    } catch (...) {
        failure = std::current_exception();
    }
    shutdown(parent.value, SHUT_RDWR);
    int status{};
    rusage server{}, client{};
    while (wait4(pid, &status, 0, &server) < 0)
        if (errno != EINTR)
            throw std::system_error(errno, std::generic_category());
    if (getrusage(RUSAGE_SELF, &client))
        throw std::system_error(errno, std::generic_category());
    auto report = [count = options.samples](const char *name, const rusage &usage) {
        const auto us = [](timeval t) { return t.tv_sec * 1e6 + t.tv_usec; };
        std::fprintf(stderr, "%s peak-rss-KiB=%ld cpu-us/op=%.2f voluntary/op=%.2f "
                             "preemptions=%ld minor-faults=%ld major-faults=%ld\n",
                     name, usage.ru_maxrss, (us(usage.ru_utime) + us(usage.ru_stime)) / count,
                     double(usage.ru_nvcsw) / count, usage.ru_nivcsw, usage.ru_minflt, usage.ru_majflt);
    };
    if (options.samples) {
        report("client", client);
        report("export", server);
    }
    if (failure)
        std::rethrow_exception(failure);
    if (!WIFEXITED(status) || WEXITSTATUS(status))
        throw std::runtime_error("ssho-export failed");
}
} // namespace ssho
