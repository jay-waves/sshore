#pragma once
#include "types.hpp"
#include <windows.h>
#include <wil/resource.h>

namespace ssho::windows {

// WinFsp callbacks and startup handshakes need a synchronous result.
// Drain a cancelled request before releasing its buffer and OVERLAPPED.
class timed_io {
    wil::unique_handle event_{CreateEventW(nullptr, TRUE, FALSE, nullptr)};
    ULONGLONG deadline_;
    HANDLE stop_;

public:
    explicit timed_io(DWORD timeout, HANDLE stop = nullptr)
        : deadline_(GetTickCount64() + timeout), stop_(stop) {}

    expected<DWORD> read(HANDLE handle, void *data, DWORD size) {
        return transfer(handle, [&](DWORD *bytes, OVERLAPPED *op) {
            return ReadFile(handle, data, size, bytes, op);
        });
    }

    expected<DWORD> write(HANDLE handle, const void *data, DWORD size) {
        return transfer(handle, [&](DWORD *bytes, OVERLAPPED *op) {
            return WriteFile(handle, data, size, bytes, op);
        });
    }

private:
    expected<DWORD> transfer(HANDLE handle, auto issue) {
        if (!event_) return unexpected_error(std::errc::not_enough_memory);
        OVERLAPPED op{};
        op.hEvent = event_.get();
        DWORD count{};
        if (issue(&count, &op)) return count;
        const auto status = GetLastError();
        if (status != ERROR_IO_PENDING)
            return std::unexpected(error_code(status, std::system_category()));

        const auto now = GetTickCount64();
        const DWORD timeout = now < deadline_ ? static_cast<DWORD>(deadline_ - now) : 0;
        HANDLE events[]{event_.get(), stop_};
        const auto ready = WaitForMultipleObjects(stop_ ? 2 : 1, events, FALSE, timeout);
        if (ready == WAIT_OBJECT_0) {
            if (GetOverlappedResult(handle, &op, &count, FALSE)) return count;
            return std::unexpected(error_code(GetLastError(), std::system_category()));
        }
        const auto error = GetLastError();
        CancelIoEx(handle, &op);
        GetOverlappedResult(handle, &op, &count, TRUE);
        if (ready == WAIT_FAILED) return std::unexpected(error_code(error, std::system_category()));
        return unexpected_error(ready == WAIT_TIMEOUT ? std::errc::timed_out : std::errc::operation_canceled);
    }
};

} // namespace ssho::windows
