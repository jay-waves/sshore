#include "client_io.hpp"
#include <windows.h>
#include <algorithm>

using namespace ssho;

namespace pty {
error_code write_stdout(std::string_view data) {
    while (!data.empty()) {
        DWORD n{};
        if (!WriteFile(GetStdHandle(STD_OUTPUT_HANDLE), data.data(),
                       static_cast<DWORD>(std::min<size_t>(data.size(), MAXDWORD)), &n, nullptr))
            return {static_cast<int>(GetLastError()), std::system_category()};
        if (!n) return std::make_error_code(std::errc::io_error);
        data.remove_prefix(n);
    }
    return {};
}

error_code read_stdin(char *data, size_t cap, size_t &count, bool &eof) {
    DWORD available{};
    if (!PeekNamedPipe(GetStdHandle(STD_INPUT_HANDLE), nullptr, 0, nullptr, &available, nullptr)) {
        auto e = GetLastError();
        if (e == ERROR_BROKEN_PIPE) { eof = true; count = 0; return {}; }
        return {static_cast<int>(e), std::system_category()};
    }
    if (!available) { count = 0; eof = false; return {}; }
    DWORD n{};
    if (!ReadFile(GetStdHandle(STD_INPUT_HANDLE), data, static_cast<DWORD>(std::min<size_t>(cap, MAXDWORD)), &n, nullptr)) {
        auto e = GetLastError();
        if (e == ERROR_BROKEN_PIPE) { eof = true; count = 0; return {}; }
        return {static_cast<int>(e), std::system_category()};
    }
    count = n; eof = n == 0;
    return {};
}
} // namespace pty
