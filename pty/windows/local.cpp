#include "session.hpp"
#include "environment.hpp"
#include "try.hpp"
#include "process_tree.hpp"
#include "corepty.h"

#include <windows.h>
#include <boost/corosio/win_object_handle.hpp>
#include "windows/pipe.hpp"
#include "windows/text.hpp"
#include <wil/stl.h>
#include <wil/win32_helpers.h>
#include <algorithm>
#include <array>
#include <condition_variable>
#include <cstring>
#include <filesystem>
#include <memory>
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

using windows::wide;

struct windows_session final : session {
    csio::win_object_handle activity, exited;
    HANDLE wake{};
    explicit windows_session(csio::io_context &context) : activity(context), exited(context) {}

    static task<results<>> ready(csio::win_object_handle &handle) {
        co_return co_await handle.wait();
    }

    void watch(waits &pending_io, bool readable, bool writable) override {
        std::lock_guard lock(mutex);
        if (!exit_code) pending_io.push_back(ready(exited));
        if (!readable && !writable) return;
        // Check the queues under the same lock used to publish notifications.
        if ((readable && (eof || !buffered.empty())) ||
            (writable && (pending.empty() || write_error)))
            SetEvent(wake);
        else
            ResetEvent(wake);
        pending_io.push_back(ready(activity));
    }

    process_tree tree;
    wil::unique_handle process;
    windows::pipe_endpoint io;
    HPCON pseudoconsole{};
    size dimensions{};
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
    u32 process_id() const override { return GetProcessId(process.get()); }
    str foreground_name() override {
        std::lock_guard lock(mutex);
        if (closed || exit_code) return {};
        return tree.companion_name(GetProcessId(process.get()));
    }
    result<void> start(const spawn_options &options) {
        if (!options.initial_size.valid())
            return unexpected_error(std::errc::invalid_argument);
        {
            TRY_VALUE(pipes, windows::make_pipe_pair());
            auto &[parent, console] = pipes;
            dimensions = options.initial_size;
            COORD initial{static_cast<SHORT>(options.initial_size.columns),
                             static_cast<SHORT>(options.initial_size.rows)};
            auto hr = core_pty_open(initial, console.read.get(), console.write.get(), &pseudoconsole);
            if (FAILED(hr)) return std::unexpected(win_error(hr));
            io = std::move(parent);
        }

        SIZE_T attr_size{};
        InitializeProcThreadAttributeList(nullptr, 2, 0, &attr_size);
        std::vector<std::byte> attr_storage(attr_size);
        auto attrs = reinterpret_cast<LPPROC_THREAD_ATTRIBUTE_LIST>(attr_storage.data());
        if (!InitializeProcThreadAttributeList(attrs, 2, 0, &attr_size)) return std::unexpected(win_error());
        auto guard = wil::scope_exit([&] { DeleteProcThreadAttributeList(attrs); });
        if (auto attached = tree.attach(attrs); !attached) return attached;
        if (!UpdateProcThreadAttribute(attrs, 0, PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, pseudoconsole, sizeof(pseudoconsole), nullptr, nullptr))
            return std::unexpected(win_error());
        TRY_VALUE(directory, options.directory.empty() ? wstr{} : wide(options.directory));
        TRY_VALUE(values, environment::inherit(options));
        TRY_VALUE(shell, shell_command(options, values, directory));
        auto &[executable, command] = shell;
        const auto name = std::filesystem::path(executable).filename().u8string();
        shell_name.assign(reinterpret_cast<const char *>(name.data()), name.size());
        auto env = values.block();
        STARTUPINFOEXW startup{}; startup.StartupInfo.cb = sizeof(startup); startup.lpAttributeList = attrs;
        wil::unique_process_information info;
        // Windows can copy redirected standard handles even with inheritance disabled.
        // Let console attachment populate them instead of leaking the worker protocol.
        {
            static std::mutex spawn_mutex;
            std::lock_guard lock(spawn_mutex);
            const DWORD ids[]{STD_INPUT_HANDLE, STD_OUTPUT_HANDLE, STD_ERROR_HANDLE};
            HANDLE saved[3]{};
            int count{};
            auto restore = wil::scope_exit([&] {
                for (int i = 0; i < count; ++i) SetStdHandle(ids[i], saved[i]);
            });
            for (auto id : ids) {
                saved[count] = GetStdHandle(id);
                if (!SetStdHandle(id, nullptr)) return std::unexpected(win_error());
                ++count;
            }
            if (!CreateProcessW(executable.c_str(), command.data(), nullptr, nullptr, FALSE,
                                EXTENDED_STARTUPINFO_PRESENT | CREATE_UNICODE_ENVIRONMENT,
                                env.data(), directory.empty() ? nullptr : directory.c_str(),
                                &startup.StartupInfo, &info)) return std::unexpected(win_error());
        }
        process.reset(std::exchange(info.hProcess, nullptr));
        wil::unique_handle changed_event(CreateEventW(nullptr, TRUE, FALSE, nullptr));
        if (!changed_event) return std::unexpected(win_error());
        if (auto ec = activity.assign(reinterpret_cast<uintptr_t>(changed_event.get())))
            return std::unexpected(ec);
        wake = changed_event.release();
        wil::unique_handle child;
        if (!DuplicateHandle(GetCurrentProcess(), process.get(), GetCurrentProcess(),
                             child.put(), SYNCHRONIZE, FALSE, 0))
            return std::unexpected(win_error());
        if (auto ec = exited.assign(reinterpret_cast<uintptr_t>(child.get())))
            return std::unexpected(ec);
        child.release();
        writer = std::jthread([this] {
            std::unique_lock lock(mutex);
            while (true) {
                changed.wait(lock, [&] { return closed || exit_code || input_eof || !pending.empty(); });
                if (closed || exit_code || pending.empty()) break;
                DWORD written{};
                lock.unlock();
                auto ok = WriteFile(io.write.get(), pending.data(), static_cast<DWORD>(pending.size()),
                                    &written, nullptr);
                auto error = ok ? error_code{} : win_error();
                lock.lock();
                if (error) {
                    write_error = error;
                    SetEvent(wake);
                    break;
                }
                pending.erase(0, written);
                if (pending.empty()) SetEvent(wake);
            }
            io.write.reset();
        });
        reader = std::jthread([this](std::stop_token stop) {
            std::array<char, 16384> bytes{};
            while (!stop.stop_requested()) {
                DWORD count{};
                if (!ReadFile(io.read.get(), bytes.data(), static_cast<DWORD>(bytes.size()), &count, nullptr) || !count) break;
                std::unique_lock lock(mutex);
                changed.wait(lock, [&] { return closed || buffered.size() + count <= 256 * 1024; });
                if (closed) continue;
                buffered.append(bytes.data(), count);
                SetEvent(wake);
            }
            std::lock_guard lock(mutex);
            eof = true;
            SetEvent(wake);
        });
        return {};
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
        if (closed || input_eof || exit_code) return unexpected_error(std::errc::broken_pipe);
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
            return unexpected_error(std::errc::invalid_argument);
        if (closed || exit_code || !pseudoconsole) return unexpected_error(std::errc::bad_file_descriptor);
        return resize_locked(value);
    }
    result<void> resize_locked(size value) {
        auto hr = core_pty_resize(pseudoconsole, {static_cast<SHORT>(value.columns), static_cast<SHORT>(value.rows)});
        if (FAILED(hr)) return std::unexpected(win_error(hr));
        dimensions = value;
        return {};
    }
    result<void> signal(str_view name) override {
        std::lock_guard lock(mutex);
        if (closed || exit_code || !process.get()) return unexpected_error(std::errc::no_such_process);
        // CoreHost repaints on a same-size resize, preserving line wrapping.
        if (name == "WINCH") return resize_locked(dimensions);
        if (name == "TERM" || name == "KILL") return tree.kill(name == "KILL" ? 137 : 143);
        return unexpected_error(std::errc::operation_not_supported);
    }
    result<wait_result> wait() override {
        std::unique_lock lock(mutex);
        if (exit_code) return wait_result{true, exit_code};
        if (closed || !process.get()) return unexpected_error(std::errc::bad_file_descriptor);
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
        else {
            if (process && pseudoconsole) {
                // Keep draining CoreHost while the child handles console shutdown.
                auto host = std::exchange(pseudoconsole, nullptr);
                shutdown = std::jthread([this, host] {
                    auto hr = core_pty_close(host);
                    if (FAILED(hr)) shutdown_error = win_error(hr);
                });
                WaitForSingleObject(process.get(), 2000);
            }
            auto stopped = tree.close();
            if (shutdown.joinable()) shutdown.join();
            if (!stopped) shutdown_error = stopped.error();
        }
        if (writer.joinable()) writer.join();
        if (reader.joinable()) reader.join();
        process.reset();
        io.read.reset();
        if (shutdown_error) return std::unexpected(shutdown_error);
        return {};
    }
};
}

result<box<session>> start_local(csio::io_context &context, const spawn_options &options) {
    try {
        auto value = std::make_unique<windows_session>(context);
        TRY(value->start(options));
        return box<session>(std::move(value));
    } catch (const wil::ResultException &e) {
        return std::unexpected(win_error(e.GetErrorCode()));
    } catch (const std::system_error &e) { return std::unexpected(e.code()); }
      catch (...) { return unexpected_error(std::errc::io_error); }
}

} // namespace pty
