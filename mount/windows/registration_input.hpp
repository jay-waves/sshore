#pragma once

#include <iostream>
#include <streambuf>
#include <windows.h>

namespace ssho::windows {

// Credentials and registration share one buffered reader before Corosio
// adopts stdin. The CRT cannot read an overlapped pipe with a null OVERLAPPED.
class registration_input final : public std::streambuf {
    char data_[4096];
    std::streambuf *previous_ = std::cin.rdbuf(this);

    int_type underflow() override {
        HANDLE input = GetStdHandle(STD_INPUT_HANDLE);
        OVERLAPPED op{};
        DWORD size{};
        if (!ReadFile(input, data_, sizeof(data_), &size, &op) &&
            (GetLastError() != ERROR_IO_PENDING || !GetOverlappedResult(input, &op, &size, TRUE)))
            return traits_type::eof();
        if (!size) return traits_type::eof();
        setg(data_, data_, data_ + size);
        return traits_type::to_int_type(*gptr());
    }

public:
    ~registration_input() override { std::cin.rdbuf(previous_); }
};

} // namespace ssho::windows
