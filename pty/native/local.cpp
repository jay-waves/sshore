#include "session.hpp"
#include "process_tree.hpp"
#include "corepty.h"

#include <windows.h>
#include <wil/resource.h>
#include <algorithm>
#include <array>
#include <condition_variable>
#include <cstring>
#include <memory>
#include <map>
#include <mutex>
#include <string>
#include <system_error>
#include <thread>
#include <utility>
#include <vector>

using namespace ssho;

namespace pty {
namespace {

error_code win_error(DWORD value = GetLastError()) { return {static_cast<int>(value), std::system_category()}; }

std::wstring wide(str_view text) {
    if (text.empty() || text.size() > INT_MAX || text.find('\0') != str_view::npos)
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

struct environment_order {
    bool operator()(const wstr &a, const wstr &b) const {
        return CompareStringOrdinal(a.c_str(), -1, b.c_str(), -1, TRUE) == CSTR_LESS_THAN;
    }
};

wstr environment_block(const opt<vec<str>> &values) {
    if (!values) return {};
    std::map<wstr, wstr, environment_order> entries;
    for (const auto &value : *values) {
        auto entry = wide(value);
        auto split = entry.find(L'=', entry.front() == L'=' ? 1 : 0);
        if (split == wstr::npos) throw std::invalid_argument("invalid environment entry");
        entries[entry.substr(0, split)] = std::move(entry);
    }
    if (!entries.contains(L"SYSTEMROOT")) {
        wchar_t root[MAX_PATH];
        auto n = GetWindowsDirectoryW(root, MAX_PATH);
        if (!n || n >= MAX_PATH) throw std::system_error(win_error());
        entries[L"SYSTEMROOT"] = wstr(L"SYSTEMROOT=") + root;
    }
    wstr block;
    for (const auto &[key, value] : entries) {
        block.append(value);
        block.push_back(L'\0');
    }
    return block;
}

struct windows_session final : session {
    process_tree tree;
    wil::unique_handle process, input, output;
    HPCON pseudoconsole{};
    std::jthread reader, writer, shutdown;
    std::condition_variable changed;
    str pending;
    bool input_eof{};
    error_code write_error, shutdown_error;
    std::mutex mutex;
    str buffered;
    bool eof{}, closed{};
    opt<int> exit_code;

    ~windows_session() override { (void)close(); }
    str foreground_name() override {
        std::lock_guard lock(mutex);
        if (closed || exit_code) return {};
        return tree.companion_name(GetProcessId(process.get()));
    }
    void start(const spawn_options &options) {
        if (options.command.empty() || !options.initial_size.valid())
            throw std::system_error(std::make_error_code(std::errc::invalid_argument));
        SECURITY_ATTRIBUTES sa{sizeof(sa), nullptr, TRUE};
        wil::unique_handle child_input, child_output;
        if (!CreatePipe(child_input.put(), input.put(), &sa, 0) ||
            !CreatePipe(output.put(), child_output.put(), &sa, 0))
            throw std::system_error(win_error());
        if (!SetHandleInformation(input.get(), HANDLE_FLAG_INHERIT, 0) ||
            !SetHandleInformation(output.get(), HANDLE_FLAG_INHERIT, 0)) throw std::system_error(win_error());
        COORD dimensions{static_cast<SHORT>(options.initial_size.columns), static_cast<SHORT>(options.initial_size.rows)};
        if (FAILED(core_pty_open(dimensions, child_input.get(), child_output.get(), &pseudoconsole)))
            throw std::runtime_error("CorePTY open failed");
        child_input.reset(); child_output.reset();

        SIZE_T attr_size{};
        InitializeProcThreadAttributeList(nullptr, 2, 0, &attr_size);
        std::vector<std::byte> attr_storage(attr_size);
        auto attrs = reinterpret_cast<LPPROC_THREAD_ATTRIBUTE_LIST>(attr_storage.data());
        if (!InitializeProcThreadAttributeList(attrs, 2, 0, &attr_size)) throw std::system_error(win_error());
        auto guard = wil::scope_exit([&] { DeleteProcThreadAttributeList(attrs); });
        if (auto attached = tree.attach(attrs); !attached) throw std::system_error(attached.error());
        if (!UpdateProcThreadAttribute(attrs, 0, PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, pseudoconsole, sizeof(pseudoconsole), nullptr, nullptr))
            throw std::system_error(win_error());
        auto command = wide(options.command);
        auto directory = options.directory.empty() ? wstr{} : wide(options.directory);
        auto env = environment_block(options.environment);
        STARTUPINFOEXW startup{}; startup.StartupInfo.cb = sizeof(startup); startup.lpAttributeList = attrs;
        wil::unique_process_information info;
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
            if (!CreateProcessW(nullptr, command.data(), nullptr, nullptr, FALSE,
                                EXTENDED_STARTUPINFO_PRESENT | CREATE_UNICODE_ENVIRONMENT,
                                env.empty() ? nullptr : env.data(), directory.empty() ? nullptr : directory.c_str(),
                                &startup.StartupInfo, info.put())) throw std::system_error(win_error());
        }
        process.reset(std::exchange(info.hProcess, nullptr));
        writer = std::jthread([this] {
            std::unique_lock lock(mutex);
            while (true) {
                changed.wait(lock, [&] { return closed || exit_code || input_eof || !pending.empty(); });
                if (closed || exit_code || pending.empty()) break;
                DWORD written{};
                lock.unlock();
                auto ok = WriteFile(input.get(), pending.data(), static_cast<DWORD>(pending.size()),
                                    &written, nullptr);
                auto error = ok ? error_code{} : win_error();
                lock.lock();
                if (error) {
                    write_error = error;
                    break;
                }
                pending.erase(0, written);
            }
            input.reset();
        });
        reader = std::jthread([this](std::stop_token stop) {
            std::array<char, 16384> bytes{};
            while (!stop.stop_requested()) {
                DWORD count{};
                if (!ReadFile(output.get(), bytes.data(), static_cast<DWORD>(bytes.size()), &count, nullptr) || !count) break;
                std::unique_lock lock(mutex);
                changed.wait(lock, [&] { return closed || buffered.size() + count <= 256 * 1024; });
                if (closed) continue;
                buffered.append(bytes.data(), count);
            }
            std::lock_guard lock(mutex); eof = true;
        });
    }
    result<read_result> read(std::span<std::byte> target) override {
        std::lock_guard lock(mutex);
        auto count = (std::min)(target.size(), buffered.size());
        std::memcpy(target.data(), buffered.data(), count);
        buffered.erase(0, count);
        changed.notify_all();
        return read_result{count, eof && buffered.empty()};
    }
    result<usize> write(bytes_view data) override {
        std::lock_guard lock(mutex);
        if (write_error) return std::unexpected(write_error);
        if (closed || input_eof || exit_code) return std::unexpected(std::make_error_code(std::errc::broken_pipe));
        if (!pending.empty()) return 0;
        pending.assign(reinterpret_cast<const char *>(data.data()), data.size());
        changed.notify_all();
        return data.size();
    }
    result<void> close_write() override {
        std::lock_guard lock(mutex);
        input_eof = true;
        changed.notify_all();
        return {};
    }
    result<void> resize(size value) override {
        std::lock_guard lock(mutex);
        if (!value.valid())
            return std::unexpected(std::make_error_code(std::errc::invalid_argument));
        if (closed || exit_code || !pseudoconsole) return std::unexpected(std::make_error_code(std::errc::bad_file_descriptor));
        if (FAILED(core_pty_resize(pseudoconsole, {static_cast<SHORT>(value.columns), static_cast<SHORT>(value.rows)})))
            return std::unexpected(std::make_error_code(std::errc::io_error));
        return {};
    }
    result<void> signal(str_view name) override {
        std::lock_guard lock(mutex);
        if (closed || exit_code || !process.get()) return std::unexpected(std::make_error_code(std::errc::no_such_process));
        if (name == "TERM" || name == "KILL") return tree.kill(name == "KILL" ? 137 : 143);
        return std::unexpected(std::make_error_code(std::errc::operation_not_supported));
    }
    result<wait_result> wait() override {
        std::unique_lock lock(mutex);
        if (exit_code) return wait_result{true, exit_code};
        if (closed || !process.get()) return std::unexpected(std::make_error_code(std::errc::bad_file_descriptor));
        DWORD result = WaitForSingleObject(process.get(), 0);
        if (result == WAIT_TIMEOUT) return wait_result{};
        if (result != WAIT_OBJECT_0) return std::unexpected(win_error());
        DWORD code{};
        if (!GetExitCodeProcess(process.get(), &code)) return std::unexpected(win_error());
        exit_code = static_cast<int>(code);
        changed.notify_all();
        // CoreHost joins its output writer on close. Keep the pump free to
        // consume the bounded reader queue while that writer finishes.
        shutdown = std::jthread([this] { stop_host(); });
        return wait_result{true, exit_code};
    }
    void stop_host() {
        if (auto r = tree.close(); !r) shutdown_error = r.error();
        if (auto host = std::exchange(pseudoconsole, nullptr)) {
            auto hr = core_pty_close(host);
            if (FAILED(hr)) shutdown_error = win_error(hr);
        }
    }
    result<void> close() override {
        {
            std::lock_guard lock(mutex);
            if (closed) return {};
            closed = true;
            changed.notify_all();
        }
        if (shutdown.joinable()) shutdown.join();
        else stop_host();
        if (writer.joinable()) writer.join();
        if (reader.joinable()) reader.join();
        process.reset();
        output.reset();
        if (shutdown_error) return std::unexpected(shutdown_error);
        return {};
    }
};
}

result<box<session>> start_local(const spawn_options &options) {
    try {
        auto value = std::make_unique<windows_session>();
        value->start(options);
        return box<session>(std::move(value));
    } catch (const std::system_error &e) { return std::unexpected(e.code()); }
      catch (...) { return std::unexpected(std::make_error_code(std::errc::io_error)); }
}

result<int> run_wsl_worker(str_view distro, str_view command) try {
    auto name = wide(distro);
    auto worker = wide(command);
    using launch_fn = HRESULT(WINAPI *)(PCWSTR, PCWSTR, BOOL, HANDLE, HANDLE, HANDLE, HANDLE *);
    wil::unique_hmodule library(
        LoadLibraryExW(L"wslapi.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32));
    if (!library) return std::unexpected(win_error());
    auto launch = reinterpret_cast<launch_fn>(GetProcAddress(library.get(), "WslLaunch"));
    if (!launch) return std::unexpected(win_error());
    wil::unique_handle process;
    auto hr = launch(name.c_str(), worker.c_str(), FALSE, GetStdHandle(STD_INPUT_HANDLE),
                     GetStdHandle(STD_OUTPUT_HANDLE), GetStdHandle(STD_ERROR_HANDLE), process.put());
    if (FAILED(hr)) return std::unexpected(win_error(hr));
    if (WaitForSingleObject(process.get(), INFINITE) != WAIT_OBJECT_0)
        return std::unexpected(win_error());
    DWORD code{};
    if (!GetExitCodeProcess(process.get(), &code)) return std::unexpected(win_error());
    return static_cast<int>(code);
} catch (const std::system_error &e) {
    return std::unexpected(e.code());
}
} // namespace pty
