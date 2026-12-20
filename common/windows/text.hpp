#pragma once

#include "../types.hpp"
#include <windows.h>
#include <climits>

namespace ssho::windows {
inline result<wstr> wide(str_view text) {
    if (text.empty() || text.size() > INT_MAX || text.find('\0') != str_view::npos)
        return std::unexpected(std::make_error_code(std::errc::invalid_argument));
    int count = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, text.data(),
                    static_cast<int>(text.size()), nullptr, 0);
    if (!count) return std::unexpected(error_code(GetLastError(), std::system_category()));
    wstr result(count, L'\0');
    if (!MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, text.data(),
                 static_cast<int>(text.size()), result.data(), count))
        return std::unexpected(error_code(GetLastError(), std::system_category()));
    return result;
}

} // namespace ssho::windows
