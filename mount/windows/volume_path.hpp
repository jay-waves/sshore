#pragma once
#include <string>
#include <string_view>

namespace ssho {
inline bool valid_component(std::wstring_view name) {
    if (name.empty() || name.size() > 255 || name.back() == L'.' || name.back() == L' ' ||
        name.find_first_of(L"/\\:<>\"|?*") != name.npos)
        return false;
    for (auto c : name)
        if (c < 32 || (c >= 127 && c <= 159))
            return false;
    auto stem = name.substr(0, name.find(L'.'));
    while (stem.ends_with(L' '))
        stem.remove_suffix(1);
    if (stem.size() > 7)
        return true;
    std::wstring key(stem);
    for (auto &c : key)
        if (c >= L'a' && c <= L'z')
            c -= L'a' - L'A';
    if (key == L"CON" || key == L"PRN" || key == L"AUX" || key == L"NUL" ||
        key == L"CONIN$" || key == L"CONOUT$")
        return false;
    return !(key.size() == 4 && (key.starts_with(L"COM") || key.starts_with(L"LPT")) &&
             std::wstring_view(L"123456789\u00b9\u00b2\u00b3").contains(key[3]));
}

inline bool valid_volume_path(std::wstring_view path) {
    if (!path.starts_with(L'\\')) return false;
    while (path.size() > 1) {
        path.remove_prefix(1);
        auto end = path.find(L'\\');
        if (!valid_component(path.substr(0, end))) return false;
        if (end == path.npos) break;
        path.remove_prefix(end);
    }
    return true;
}
} // namespace ssho
