#include "session.hpp"
#include "corepty.h"

#include <windows.h>
#include <algorithm>
#include <array>
#include <cstring>
#include <memory>
#include <type_traits>
#include <mutex>
#include <string>
#include <system_error>
#include <thread>
#include <utility>
#include <vector>

namespace pty {
namespace {
using ssho::error_code;

error_code win_error(DWORD value = GetLastError()) { return {static_cast<int>(value), std::system_category()}; }

struct handle {
    HANDLE value{};
    handle() = default;
    explicit handle(HANDLE v) : value(v) {}
    handle(const handle &) = delete;
    handle &operator=(const handle &) = delete;
    handle(handle &&other) noexcept : value(std::exchange(other.value, nullptr)) {}
    handle &operator=(handle &&other) noexcept {
        if (this != &other) { reset(); value = std::exchange(other.value, nullptr); }
        return *this;
    }
    ~handle() { reset(); }
    void reset(HANDLE next = nullptr) { if (value && value != INVALID_HANDLE_VALUE) CloseHandle(value); value = next; }
};

std::wstring wide(ssho::str_view text) {
    if (text.empty() || text.size() > INT_MAX || text.find('\0') != ssho::str_view::npos)
        throw std::system_error(std::make_error_code(std::errc::invalid_argument));
    int count = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, text.data(),
                    static_cast<int>(text.size()), nullptr, 0);
    if (!count) throw std::system_error(win_error());
    std::wstring command(count, L'\0');
    if (!MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, text.data(),
                 static_cast<int>(text.size()), command.data(), count))
        throw std::system_error(win_error());
    return command;
}

struct windows_session final : session {
    handle job, process, input, output;
    HPCON pseudoconsole{};
    std::jthread reader;
    std::mutex mutex;
    ssho::str buffered;
    bool eof{}, closed{};
    ssho::opt<int> exit_code;

    ~windows_session() override { (void)close(); }
    void start(const spawn_options &options) {
        if (options.command.empty() || !options.initial_size.columns || !options.initial_size.rows ||
            options.initial_size.columns > 32767 || options.initial_size.rows > 32767)
            throw std::system_error(std::make_error_code(std::errc::invalid_argument));
        job = handle(CreateJobObjectW(nullptr, nullptr));
        if (!job.value) throw std::system_error(win_error());
        JOBOBJECT_EXTENDED_LIMIT_INFORMATION limits{};
        limits.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
        if (!SetInformationJobObject(job.value, JobObjectExtendedLimitInformation, &limits, sizeof(limits)))
            throw std::system_error(win_error());
        SECURITY_ATTRIBUTES sa{sizeof(sa), nullptr, TRUE};
        HANDLE in_read{}, in_write{}, out_read{}, out_write{};
        if (!CreatePipe(&in_read, &in_write, &sa, 0)) throw std::system_error(win_error());
        input = handle(in_write);
        handle child_input(in_read);
        if (!CreatePipe(&out_read, &out_write, &sa, 0)) throw std::system_error(win_error());
        output = handle(out_read);
        handle child_output(out_write);
        if (!SetHandleInformation(input.value, HANDLE_FLAG_INHERIT, 0) ||
            !SetHandleInformation(output.value, HANDLE_FLAG_INHERIT, 0)) throw std::system_error(win_error());
        COORD dimensions{static_cast<SHORT>(options.initial_size.columns), static_cast<SHORT>(options.initial_size.rows)};
        if (FAILED(core_pty_open(dimensions, child_input.value, child_output.value, &pseudoconsole)))
            throw std::runtime_error("CorePTY open failed");
        child_input.reset(); child_output.reset();

        SIZE_T attr_size{};
        InitializeProcThreadAttributeList(nullptr, 2, 0, &attr_size);
        std::vector<std::byte> attr_storage(attr_size);
        auto attrs = reinterpret_cast<LPPROC_THREAD_ATTRIBUTE_LIST>(attr_storage.data());
        if (!InitializeProcThreadAttributeList(attrs, 2, 0, &attr_size)) throw std::system_error(win_error());
        struct attr_guard { LPPROC_THREAD_ATTRIBUTE_LIST p; ~attr_guard() { DeleteProcThreadAttributeList(p); } } guard{attrs};
        if (!UpdateProcThreadAttribute(attrs, 0, PROC_THREAD_ATTRIBUTE_JOB_LIST, &job.value, sizeof(HANDLE), nullptr, nullptr) ||
            !UpdateProcThreadAttribute(attrs, 0, PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, pseudoconsole, sizeof(pseudoconsole), nullptr, nullptr))
            throw std::system_error(win_error());
        auto command = wide(options.command);
        STARTUPINFOEXW startup{}; startup.StartupInfo.cb = sizeof(startup); startup.lpAttributeList = attrs;
        PROCESS_INFORMATION info{};
        // Windows can copy redirected standard handles even with inheritance disabled.
        // Let console attachment populate them instead of leaking the worker protocol.
        {
            static std::mutex spawn_mutex;
            std::lock_guard lock(spawn_mutex);
            struct saved_stream {
                DWORD id;
                HANDLE original;
                explicit saved_stream(DWORD stream) : id(stream), original(GetStdHandle(id)) {
                    if (!SetStdHandle(id, nullptr)) throw std::system_error(win_error());
                }
                ~saved_stream() { SetStdHandle(id, original); }
            } in(STD_INPUT_HANDLE), out(STD_OUTPUT_HANDLE), err(STD_ERROR_HANDLE);
            if (!CreateProcessW(nullptr, command.data(), nullptr, nullptr, FALSE, EXTENDED_STARTUPINFO_PRESENT,
                            nullptr, nullptr, &startup.StartupInfo, &info)) throw std::system_error(win_error());
        }
        process = handle(info.hProcess); CloseHandle(info.hThread);
        reader = std::jthread([this](std::stop_token stop) {
            std::array<char, 16384> bytes{};
            while (!stop.stop_requested()) {
                DWORD count{};
                if (!ReadFile(output.value, bytes.data(), static_cast<DWORD>(bytes.size()), &count, nullptr) || !count) break;
                std::lock_guard lock(mutex);
                buffered.append(bytes.data(), count);
            }
            std::lock_guard lock(mutex); eof = true;
        });
    }
    ssho::result<read_result> read(std::span<std::byte> target) override {
        std::lock_guard lock(mutex);
        auto count = (std::min)(target.size(), buffered.size());
        std::memcpy(target.data(), buffered.data(), count);
        buffered.erase(0, count);
        return read_result{count, eof && buffered.empty()};
    }
    ssho::result<ssho::usize> write(ssho::bytes_view data) override {
        std::lock_guard lock(mutex);
        DWORD written{};
        if (!WriteFile(input.value, data.data(), static_cast<DWORD>(std::min<ssho::usize>(data.size(), MAXDWORD)), &written, nullptr))
            return std::unexpected(win_error());
        return written;
    }
    ssho::result<void> close_write() override {
        std::lock_guard lock(mutex);
        if (closed || !input.value) return std::unexpected(std::make_error_code(std::errc::bad_file_descriptor));
        input.reset();
        return {};
    }
    ssho::result<void> resize(size value) override {
        std::lock_guard lock(mutex);
        if (!value.columns || !value.rows || value.columns > 32767 || value.rows > 32767)
            return std::unexpected(std::make_error_code(std::errc::invalid_argument));
        if (closed || !pseudoconsole) return std::unexpected(std::make_error_code(std::errc::bad_file_descriptor));
        if (FAILED(core_pty_resize(pseudoconsole, {static_cast<SHORT>(value.columns), static_cast<SHORT>(value.rows)})))
            return std::unexpected(std::make_error_code(std::errc::io_error));
        return {};
    }
    ssho::result<void> signal(ssho::str_view name) override {
        std::lock_guard lock(mutex);
        if (closed || !job.value || !process.value) return std::unexpected(std::make_error_code(std::errc::no_such_process));
        if (name == "TERM" || name == "KILL") { if (!TerminateJobObject(job.value, name == "KILL" ? 137 : 143)) return std::unexpected(win_error()); return {}; }
        return std::unexpected(std::make_error_code(std::errc::operation_not_supported));
    }
    ssho::result<wait_result> wait() override {
        std::unique_lock lock(mutex);
        if (exit_code) return wait_result{eof && buffered.empty(), exit_code};
        if (closed || !process.value) return std::unexpected(std::make_error_code(std::errc::bad_file_descriptor));
        DWORD result = WaitForSingleObject(process.value, 0);
        if (result == WAIT_TIMEOUT) return wait_result{};
        if (result != WAIT_OBJECT_0) return std::unexpected(win_error());
        DWORD code{};
        if (!GetExitCodeProcess(process.value, &code)) return std::unexpected(win_error());
        exit_code = static_cast<int>(code);
        lock.unlock();
        auto shutdown = close();
        if (!shutdown) return std::unexpected(shutdown.error());
        lock.lock();
        return wait_result{eof && buffered.empty(), exit_code};
    }
    ssho::result<void> close() override {
        {
            std::lock_guard lock(mutex);
            if (closed) return {};
            closed = true;
        }
        if (job.value) job.reset();
        input.reset();
        process.reset();
        // CoreHost owns the pipe writer. Keep the reader active through shutdown.
        HRESULT hr = pseudoconsole ? core_pty_close(std::exchange(pseudoconsole, nullptr)) : S_OK;
        if (reader.joinable()) reader.join();
        output.reset();
        if (FAILED(hr)) return std::unexpected(win_error(hr));
        return {};
    }
};
}

ssho::result<ssho::box<session>> start_local(const spawn_options &options) {
    try {
        auto value = std::make_unique<windows_session>();
        value->start(options);
        return ssho::box<session>(std::move(value));
    } catch (const std::system_error &e) { return std::unexpected(e.code()); }
      catch (...) { return std::unexpected(std::make_error_code(std::errc::io_error)); }
}

ssho::result<ssho::str> delegated_cgroup() {
    return std::unexpected(std::make_error_code(std::errc::operation_not_supported));
}
ssho::result<int> run_wsl_worker(ssho::str_view distro, ssho::str_view command) try {
    auto name = wide(distro);
    auto worker = wide(command);
    using launch_fn = HRESULT(WINAPI *)(PCWSTR, PCWSTR, BOOL, HANDLE, HANDLE, HANDLE, HANDLE *);
    std::unique_ptr<std::remove_pointer_t<HMODULE>, decltype(&FreeLibrary)> library(
        LoadLibraryExW(L"wslapi.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32), FreeLibrary);
    if (!library) return std::unexpected(win_error());
    auto launch = reinterpret_cast<launch_fn>(GetProcAddress(library.get(), "WslLaunch"));
    if (!launch) return std::unexpected(win_error());
    handle process;
    auto hr = launch(name.c_str(), worker.c_str(), FALSE, GetStdHandle(STD_INPUT_HANDLE),
                     GetStdHandle(STD_OUTPUT_HANDLE), GetStdHandle(STD_ERROR_HANDLE), &process.value);
    if (FAILED(hr)) return std::unexpected(win_error(hr));
    if (WaitForSingleObject(process.value, INFINITE) != WAIT_OBJECT_0)
        return std::unexpected(win_error());
    DWORD code{};
    if (!GetExitCodeProcess(process.value, &code)) return std::unexpected(win_error());
    return static_cast<int>(code);
} catch (const std::system_error &e) {
    return std::unexpected(e.code());
}
} // namespace pty
