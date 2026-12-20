#include "session.hpp"
#include "process_tree.hpp"
#include "corepty.h"

#include <windows.h>
#include <wil/resource.h>
#include <algorithm>
#include <array>
#include <cstring>
#include <memory>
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
    ssho::process_tree tree;
    wil::unique_handle process, input, output;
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
            if (!CreateProcessW(nullptr, command.data(), nullptr, nullptr, FALSE, EXTENDED_STARTUPINFO_PRESENT,
                            nullptr, nullptr, &startup.StartupInfo, info.put())) throw std::system_error(win_error());
        }
        process.reset(std::exchange(info.hProcess, nullptr));
        reader = std::jthread([this](std::stop_token stop) {
            std::array<char, 16384> bytes{};
            while (!stop.stop_requested()) {
                DWORD count{};
                if (!ReadFile(output.get(), bytes.data(), static_cast<DWORD>(bytes.size()), &count, nullptr) || !count) break;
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
        if (!WriteFile(input.get(), data.data(), static_cast<DWORD>(std::min<ssho::usize>(data.size(), MAXDWORD)), &written, nullptr))
            return std::unexpected(win_error());
        return written;
    }
    ssho::result<void> close_write() override {
        std::lock_guard lock(mutex);
        if (closed || !input.get()) return std::unexpected(std::make_error_code(std::errc::bad_file_descriptor));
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
        if (closed || !process.get()) return std::unexpected(std::make_error_code(std::errc::no_such_process));
        if (name == "TERM" || name == "KILL") return tree.kill(name == "KILL" ? 137 : 143);
        return std::unexpected(std::make_error_code(std::errc::operation_not_supported));
    }
    ssho::result<wait_result> wait() override {
        std::unique_lock lock(mutex);
        if (exit_code) return wait_result{eof && buffered.empty(), exit_code};
        if (closed || !process.get()) return std::unexpected(std::make_error_code(std::errc::bad_file_descriptor));
        DWORD result = WaitForSingleObject(process.get(), 0);
        if (result == WAIT_TIMEOUT) return wait_result{};
        if (result != WAIT_OBJECT_0) return std::unexpected(win_error());
        DWORD code{};
        if (!GetExitCodeProcess(process.get(), &code)) return std::unexpected(win_error());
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
        auto stopped = tree.close();
        input.reset();
        process.reset();
        // CoreHost owns the pipe writer. Keep the reader active through shutdown.
        HRESULT hr = pseudoconsole ? core_pty_close(std::exchange(pseudoconsole, nullptr)) : S_OK;
        if (reader.joinable()) reader.join();
        output.reset();
        if (FAILED(hr)) return std::unexpected(win_error(hr));
        return stopped;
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

ssho::result<int> run_wsl_worker(ssho::str_view distro, ssho::str_view command) try {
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
