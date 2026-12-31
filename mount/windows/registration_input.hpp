#pragma once

#include <iostream>
#include <streambuf>
#include <stop_token>
#include <system_error>
#include <windows.h>
#include <wil/resource.h>

namespace ssho::windows {

// Keep credentials and subsequent control messages in the same buffer.
class registration_input final : public std::streambuf {
    char data_[4096];
    std::streambuf *previous_ = std::cin.rdbuf(this);

    int_type underflow() override {
        if (!wait({}, INFINITE) || gptr() == egptr()) return traits_type::eof();
        return traits_type::to_int_type(*gptr());
    }

public:
    // False means timeout or shutdown. EOF is ready for getline.
    bool wait(std::stop_token stop, DWORD timeout) {
        if (gptr() != egptr()) return true;
        HANDLE input = GetStdHandle(STD_INPUT_HANDLE);
        wil::unique_handle event{CreateEventW(nullptr, TRUE, FALSE, nullptr)};
        if (!event) throw std::system_error(GetLastError(), std::system_category());
        OVERLAPPED op{};
        op.hEvent = event.get();
        DWORD size{};
        if (!ReadFile(input, data_, sizeof(data_), &size, &op)) {
            if (GetLastError() != ERROR_IO_PENDING) return true;
            std::stop_callback cancel(stop, [&] { CancelIoEx(input, &op); });
            if (!GetOverlappedResultEx(input, &op, &size, timeout, FALSE)) {
                const auto error = GetLastError();
                if (error != WAIT_TIMEOUT) return error != ERROR_OPERATION_ABORTED;
                CancelIoEx(input, &op);
                // A racing completion owns bytes that must survive the timeout.
                if (!GetOverlappedResult(input, &op, &size, TRUE))
                    return GetLastError() != ERROR_OPERATION_ABORTED;
            }
        }
        setg(data_, data_, data_ + size);
        return true;
    }

    ~registration_input() override { std::cin.rdbuf(previous_); }
};

inline registration_input &mount_input() {
    static registration_input input;
    return input;
}

} // namespace ssho::windows
