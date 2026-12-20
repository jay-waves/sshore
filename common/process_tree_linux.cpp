#include "unique_fd.hpp"
#include "procfs_linux.hpp"
#include "process_tree.hpp"

#include <cerrno>
#include <chrono>
#include <cstdlib>
#include <filesystem>
#include <sstream>
#include <utility>
#include <fcntl.h>
#include <linux/sched.h>
#include <poll.h>
#include <signal.h>
#include <sys/syscall.h>
#include <sys/vfs.h>
#include <unistd.h>

namespace ssho {
namespace {
error_code last_error() { return {errno, std::generic_category()}; }

using fd = unique_fd;

result<str> delegated_cgroup() {
    str cgroup_path;
    auto cgroup = procfs::read_self("cgroup");
    if (!cgroup) return std::unexpected(cgroup.error());
    std::istringstream input(std::move(*cgroup));
    str line;
    while (std::getline(input, line)) if (line.starts_with("0::")) {
        cgroup_path = line.substr(3);
        if (cgroup_path.empty() || cgroup_path.front() != '/' || cgroup_path.find("..") != str::npos || cgroup_path.find('\\') != str::npos)
            return std::unexpected(std::make_error_code(std::errc::invalid_argument));
        break;
    }
    if (cgroup_path.empty()) return std::unexpected(std::make_error_code(std::errc::no_such_device));

    auto mountinfo = procfs::read_self("mountinfo");
    if (!mountinfo) return std::unexpected(mountinfo.error());
    std::istringstream mounts(std::move(*mountinfo));
    while (std::getline(mounts, line)) {
        auto separator = line.find(" - cgroup2 ");
        if (separator == str::npos) continue;
        std::istringstream before(line.substr(0, separator));
        str id, parent, device, root, mountpoint;
        if (!(before >> id >> parent >> device >> root >> mountpoint)) continue;
        if (root != "/" && cgroup_path != root && !(cgroup_path.size() > root.size() && cgroup_path.starts_with(root) && cgroup_path[root.size()] == '/')) continue;
        auto relative = cgroup_path.substr(root == "/" ? 1 : root.size());
        while (!relative.empty() && relative.front() == '/') relative.erase(relative.begin());
        std::filesystem::path base = std::filesystem::path(mountpoint) / relative;
        struct statfs raw{};
        if (::statfs(base.c_str(), &raw) < 0) return std::unexpected(last_error());
        if (static_cast<unsigned long>(raw.f_type) != 0x63677270UL)
            return std::unexpected(std::make_error_code(std::errc::operation_not_supported));
        if (::access((base / "cgroup.procs").c_str(), W_OK) < 0 || ::access(base.c_str(), W_OK) < 0)
            return std::unexpected(last_error());
        return base.string();
    }
    return std::unexpected(std::make_error_code(std::errc::operation_not_supported));
}

error_code remove_tree(const std::filesystem::path &path) {
    error_code ec;
    std::filesystem::directory_iterator it(path, ec);
    for (; !ec && it != std::filesystem::directory_iterator{}; it.increment(ec)) {
        if (it->is_directory(ec)) {
            if (auto err = remove_tree(it->path())) return err;
        }
    }
    if (ec) return ec;
    if (::rmdir(path.c_str()) < 0 && errno != ENOENT) return last_error();
    return {};
}
} // namespace

struct process_tree::state {
    str path;
    fd dir, killer, events;
    bool killed{};
};

process_tree::process_tree() : impl(std::make_unique<state>()) {}
process_tree::~process_tree() { (void)close(); }

result<void> process_tree::create(const str &delegated_parent) {
    if (!impl->path.empty()) return std::unexpected(std::make_error_code(std::errc::operation_in_progress));
    auto parent = delegated_parent.empty() ? delegated_cgroup() : result<str>{delegated_parent};
    if (!parent) return std::unexpected(parent.error());
    auto path = *parent + "/ssho-task-XXXXXX";
    if (!::mkdtemp(path.data())) return std::unexpected(last_error());
    impl->path = std::move(path);
    impl->dir = fd(::open(impl->path.c_str(), O_RDONLY | O_DIRECTORY | O_CLOEXEC));
    if (impl->dir.value < 0) return std::unexpected(last_error());
    impl->events = fd(::openat(impl->dir.value, "cgroup.events", O_RDONLY | O_CLOEXEC));
    if (impl->events.value < 0) return std::unexpected(last_error());
    impl->killer = fd(::openat(impl->dir.value, "cgroup.kill", O_WRONLY | O_CLOEXEC));
    if (impl->killer.value < 0) return std::unexpected(last_error());
    return {};
}

result<int> process_tree::clone_child() {
    if (impl->killer.value < 0 || impl->killed)
        return std::unexpected(std::make_error_code(std::errc::invalid_argument));
    struct clone_args args{};
    args.flags = CLONE_INTO_CGROUP;
    args.exit_signal = SIGCHLD;
    args.cgroup = static_cast<__u64>(impl->dir.value);
    auto pid = ::syscall(SYS_clone3, &args, sizeof(args));
    if (pid < 0) return std::unexpected(last_error());
    return static_cast<int>(pid);
}

result<void> process_tree::kill(unsigned) {
    if (impl->killer.value < 0 || impl->killed) return {};
    ssize_t n;
    do n = ::write(impl->killer.value, "1", 1); while (n < 0 && errno == EINTR);
    if (n < 0) return std::unexpected(last_error());
    if (n != 1) return std::unexpected(std::make_error_code(std::errc::io_error));
    impl->killed = true;
    return {};
}

result<void> process_tree::wait_empty() {
    using namespace std::chrono;
    if (impl->events.value < 0) return {};
    auto deadline = steady_clock::now() + seconds(2);
    pollfd event{impl->events.value, POLLPRI, 0};
    for (;;) {
        char buf[512];
        auto n = ::pread(event.fd, buf, sizeof(buf), 0);
        if (n < 0 && errno != EINTR) return std::unexpected(last_error());
        if (n > 0 && str_view(buf, static_cast<size_t>(n)).contains("populated 0\n")) return {};
        auto left = ceil<milliseconds>(deadline - steady_clock::now()).count();
        if (left <= 0) return std::unexpected(std::make_error_code(std::errc::timed_out));
        if (n < 0) continue;
        if (::poll(&event, 1, static_cast<int>(left)) < 0 && errno != EINTR)
            return std::unexpected(last_error());
    }
}

result<void> process_tree::close() {
    if (impl->path.empty()) return {};
    if (auto r = kill(); !r) return r;
    if (auto r = wait_empty(); !r) return r;
    if (auto ec = remove_tree(impl->path)) return std::unexpected(ec);
    *impl = state{};
    return {};
}
} // namespace ssho
