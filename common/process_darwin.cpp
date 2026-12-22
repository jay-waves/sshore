#include "process.hpp"
#include "try.hpp"

#include <cerrno>
#include <format>
#include <libproc.h>
#include <sys/sysctl.h>
#include <sys/proc.h>
#include <unistd.h>
#include <utility>

namespace ssho::process {
namespace {
result<kinfo_proc> live_process(u32 pid) {
    if (!pid || !std::in_range<pid_t>(pid)) return unexpected_error(std::errc::no_such_process);
    int mib[]{CTL_KERN, KERN_PROC, KERN_PROC_PID, static_cast<int>(pid)};
    kinfo_proc info{};
    auto length = sizeof(info);
    if (::sysctl(mib, 4, &info, &length, nullptr, 0) < 0)
        return std::unexpected(error_code(errno, std::generic_category()));
    const auto &p = info.kp_proc;
    if (length != sizeof(info) || p.p_pid != static_cast<pid_t>(pid) ||
        info.kp_eproc.e_ucred.cr_uid != ::geteuid() || !p.p_stat || p.p_stat == SZOMB)
        return unexpected_error(std::errc::no_such_process);
    return info;
}
}

result<str> live_identity(u32 pid) {
    TRY_VALUE(info, live_process(pid));
    const auto stamp = info.kp_proc.p_starttime;
    return std::format("{}:{:06}", stamp.tv_sec, stamp.tv_usec);
}

result<str> process_name(u32 pid) {
    TRY_VALUE(info, live_process(pid));
    return str(info.kp_proc.p_comm);
}

result<str> working_directory(u32 pid) {
    TRY_VALUE(before, live_identity(pid));
    proc_vnodepathinfo paths{};
    if (::proc_pidinfo(static_cast<int>(pid), PROC_PIDVNODEPATHINFO, 0, &paths, sizeof(paths)) !=
        static_cast<int>(sizeof(paths)))
        return unexpected_error(std::errc::no_such_process);
    TRY_VALUE(after, live_identity(pid));
    if (before != after) return unexpected_error(std::errc::no_such_process);
    return str(paths.pvi_cdir.vip_path);
}
} // namespace ssho::process
