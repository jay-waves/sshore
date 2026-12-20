#include "session.hpp"
#include "corepty.h"
#include <string>
#include <system_error>
#include <thread>
#include <vector>

namespace {
void check(BOOL ok) {
    if (!ok)
        throw std::system_error(GetLastError(), std::system_category());
}

struct handle {
    HANDLE value{};
    handle() = default;
    handle(const handle &) = delete;
    handle &operator=(const handle &) = delete;
    void close() {
        if (value)
            CloseHandle(value);
        value = nullptr;
    }
    ~handle() { close(); }
};

struct local_session final : session {
    handle job, child, input, output;
    HPCON token{};
    std::jthread reader;

    ~local_session() override {
        job.close();
        child.close();
        input.close();
        if (token)
            core_pty_close(token);
        // reader drains the last bytes and joins before output is closed.
    }

    void start(std::string_view command) {
        job.value = CreateJobObjectW(nullptr, nullptr);
        check(job.value != nullptr);
        JOBOBJECT_EXTENDED_LIMIT_INFORMATION limits{};
        limits.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
        check(SetInformationJobObject(job.value, JobObjectExtendedLimitInformation,
                                      &limits, sizeof(limits)));
        handle in, out;
        check(CreatePipe(&in.value, &input.value, nullptr, 0));
        check(CreatePipe(&output.value, &out.value, nullptr, 0));
        reader = std::jthread([this] {
            char data[16384];
            DWORD n;
            while (ReadFile(output.value, data, sizeof(data), &n, nullptr) && n)
                emit({data, n});
        });
        if (FAILED(core_pty_open({80, 24}, in.value, out.value, &token)))
            throw std::runtime_error("corepty open failed");

        STARTUPINFOEXW si{};
        si.StartupInfo.cb = sizeof(si);
        si.StartupInfo.dwFlags = STARTF_USESTDHANDLES;
        si.StartupInfo.hStdInput = si.StartupInfo.hStdOutput = si.StartupInfo.hStdError =
            INVALID_HANDLE_VALUE;
        SIZE_T size{};
        InitializeProcThreadAttributeList(nullptr, 2, 0, &size);
        std::vector<BYTE> storage(size);
        si.lpAttributeList = reinterpret_cast<LPPROC_THREAD_ATTRIBUTE_LIST>(storage.data());
        check(InitializeProcThreadAttributeList(si.lpAttributeList, 2, 0, &size));
        std::unique_ptr<std::remove_pointer_t<LPPROC_THREAD_ATTRIBUTE_LIST>, decltype(&DeleteProcThreadAttributeList)>
            attrs(si.lpAttributeList, DeleteProcThreadAttributeList);
        check(UpdateProcThreadAttribute(attrs.get(), 0, PROC_THREAD_ATTRIBUTE_JOB_LIST,
                                        &job.value, sizeof(HANDLE), nullptr, nullptr));
        check(UpdateProcThreadAttribute(attrs.get(), 0, PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE,
                                        token, sizeof(token), nullptr, nullptr));
        int count = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, command.data(),
                                        int(command.size()), nullptr, 0);
        check(count != 0);
        std::wstring line(count, 0);
        check(MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, command.data(),
                                  int(command.size()), line.data(), count));
        PROCESS_INFORMATION pi{};
        check(CreateProcessW(nullptr, line.data(), nullptr, nullptr, FALSE,
                             EXTENDED_STARTUPINFO_PRESENT, nullptr, nullptr, &si.StartupInfo, &pi));
        child.value = pi.hProcess;
        CloseHandle(pi.hThread);
    }

    void send(std::string_view bytes) override {
        DWORD n;
        check(WriteFile(input.value, bytes.data(), DWORD(bytes.size()), &n, nullptr));
        if (n != bytes.size())
            throw std::runtime_error("short corepty write");
    }
    void resize(short x, short y) override {
        if (FAILED(core_pty_resize(token, {x, y})))
            throw std::runtime_error("corepty resize failed");
    }
    std::optional<int> poll() override {
        auto result = WaitForSingleObject(child.value, 0);
        if (result == WAIT_TIMEOUT)
            return {};
        check(result == WAIT_OBJECT_0);
        DWORD code;
        check(GetExitCodeProcess(child.value, &code));
        return int(code);
    }
};
}

std::unique_ptr<session> start_local(std::string_view command) {
    auto child = std::make_unique<local_session>();
    child->start(command);
    return child;
}
