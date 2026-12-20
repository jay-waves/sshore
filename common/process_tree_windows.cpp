#include "process_tree.hpp"

#include <windows.h>
#include <wil/resource.h>

namespace ssho {
namespace {
error_code last_error() { return {static_cast<int>(GetLastError()), std::system_category()}; }
}

struct process_tree::state {
    wil::unique_handle job;
};

process_tree::process_tree() : impl(std::make_unique<state>()) {}
process_tree::~process_tree() { (void)close(); }

result<void> process_tree::attach(void *startup_attributes) {
    if (impl->job) return std::unexpected(std::make_error_code(std::errc::operation_in_progress));
    impl->job.reset(CreateJobObjectW(nullptr, nullptr));
    if (!impl->job) return std::unexpected(last_error());
    JOBOBJECT_EXTENDED_LIMIT_INFORMATION limits{};
    limits.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
    if (!SetInformationJobObject(impl->job.get(), JobObjectExtendedLimitInformation, &limits, sizeof(limits)))
        return std::unexpected(last_error());
    auto attrs = static_cast<LPPROC_THREAD_ATTRIBUTE_LIST>(startup_attributes);
    if (!UpdateProcThreadAttribute(attrs, 0, PROC_THREAD_ATTRIBUTE_JOB_LIST,
                                   impl->job.addressof(), sizeof(HANDLE), nullptr, nullptr))
        return std::unexpected(last_error());
    return {};
}

str process_tree::companion_name(u32 leader) const {
    // CoreHost has no foreground group. Only suggest a unique companion.
    struct {
        DWORD assigned, count;
        ULONG_PTR ids[2];
    } list{};
    if (!QueryInformationJobObject(impl->job.get(), JobObjectBasicProcessIdList,
                                   &list, sizeof(list), nullptr) ||
        list.assigned != 2 || list.count != 2) return {};
    auto [a, b] = list.ids;
    if (b == leader) std::swap(a, b);
    if (a != leader) return {};
    wil::unique_handle process(OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, FALSE, static_cast<DWORD>(b)));
    wchar_t path[1024];
    DWORD length = ARRAYSIZE(path);
    if (!process || !QueryFullProcessImageNameW(process.get(), 0, path, &length)) return {};
    wstr_view name(path, length);
    name.remove_prefix(name.find_last_of(L'\\') + 1);
    const int n = static_cast<int>(name.size());
    str text(WideCharToMultiByte(CP_UTF8, 0, name.data(), n, nullptr, 0, nullptr, nullptr), '\0');
    WideCharToMultiByte(CP_UTF8, 0, name.data(), n, text.data(), static_cast<int>(text.size()), nullptr, nullptr);
    return text;
}

result<void> process_tree::kill(unsigned exit_code) {
    if (impl->job && !TerminateJobObject(impl->job.get(), exit_code)) return std::unexpected(last_error());
    return {};
}

result<void> process_tree::wait_empty() {
    if (!impl->job) return {};
    const auto deadline = GetTickCount64() + 2000;
    for (;;) {
        JOBOBJECT_BASIC_ACCOUNTING_INFORMATION info{};
        if (!QueryInformationJobObject(impl->job.get(), JobObjectBasicAccountingInformation,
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
    impl->job.reset();
    return stopped;
}
} // namespace ssho
