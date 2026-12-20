#include "process_tree.hpp"

#include <windows.h>

namespace ssho {
namespace {
error_code last_error() { return {static_cast<int>(GetLastError()), std::system_category()}; }
}

struct process_tree::state {
    HANDLE job{};
    ~state() { if (job) CloseHandle(job); }
};

process_tree::process_tree() : impl(std::make_unique<state>()) {}
process_tree::~process_tree() { (void)close(); }

result<void> process_tree::attach(void *startup_attributes) {
    if (impl->job) return std::unexpected(std::make_error_code(std::errc::operation_in_progress));
    impl->job = CreateJobObjectW(nullptr, nullptr);
    if (!impl->job) return std::unexpected(last_error());
    JOBOBJECT_EXTENDED_LIMIT_INFORMATION limits{};
    limits.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
    if (!SetInformationJobObject(impl->job, JobObjectExtendedLimitInformation, &limits, sizeof(limits)))
        return std::unexpected(last_error());
    auto attrs = static_cast<LPPROC_THREAD_ATTRIBUTE_LIST>(startup_attributes);
    if (!UpdateProcThreadAttribute(attrs, 0, PROC_THREAD_ATTRIBUTE_JOB_LIST,
                                   &impl->job, sizeof(HANDLE), nullptr, nullptr))
        return std::unexpected(last_error());
    return {};
}

result<void> process_tree::kill(unsigned exit_code) {
    if (impl->job && !TerminateJobObject(impl->job, exit_code)) return std::unexpected(last_error());
    return {};
}

result<void> process_tree::wait_empty() {
    if (!impl->job) return {};
    const auto deadline = GetTickCount64() + 2000;
    for (;;) {
        JOBOBJECT_BASIC_ACCOUNTING_INFORMATION info{};
        if (!QueryInformationJobObject(impl->job, JobObjectBasicAccountingInformation,
                                       &info, sizeof(info), nullptr))
            return std::unexpected(last_error());
        if (!info.ActiveProcesses) return {};
        if (GetTickCount64() >= deadline) return std::unexpected(std::make_error_code(std::errc::timed_out));
        Sleep(10);
    }
}

result<void> process_tree::close() {
    if (!impl->job) return {};
    auto stopped = kill();
    if (stopped) stopped = wait_empty();
    CloseHandle(impl->job);
    impl->job = nullptr;
    return stopped;
}
} // namespace ssho
