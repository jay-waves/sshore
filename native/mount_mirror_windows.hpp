#pragma once
#include <windows.h>
#include <algorithm>
#include <stdexcept>
#include <string>
#include <string_view>
#include <vector>

namespace ssho {
enum class mirror_error { invalid, missing, denied };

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

struct volume_path {
    std::string path;
    std::string child; // Synthetic ancestors expose exactly this entry.
};

struct volume_mirror {
    std::vector<std::string> parts;
    bool windows;
    bool drives;

    static bool letter(char c) { return (c | 32) >= 'a' && (c | 32) <= 'z'; }

    static std::wstring utf16(std::string_view text) {
        int n = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, text.data(), int(text.size()), nullptr, 0);
        std::wstring out(n, 0);
        if (n)
            MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, text.data(), int(text.size()), out.data(), n);
        return out;
    }

    volume_mirror(std::string_view root, bool mirror, bool win)
        : windows(win), drives(win && root == "/") {
        if (!mirror || root == "/")
            return;
        root.remove_prefix(1);
        while (!root.empty()) {
            auto end = root.find('/');
            std::string part(root.substr(0, end));
            if (win && parts.empty() && part.size() == 2 && part[1] == ':' && letter(part[0]))
                part.assign(1, char(part[0] | 32));
            if (!valid_component(utf16(part)))
                throw std::invalid_argument("Invalid mirror component");
            parts.push_back(std::move(part));
            if (end == root.npos)
                break;
            root.remove_prefix(end + 1);
        }
    }

    volume_path resolve(std::string_view path, bool mutate = false) const {
        if (!path.starts_with('/'))
            throw mirror_error::invalid;
        path.remove_prefix(1);
        size_t depth = 0;
        auto relative = path;
        while (!path.empty()) {
            auto end = path.find('/');
            auto part = path.substr(0, end);
            auto name = utf16(part);
            if (!valid_component(name))
                throw mirror_error::invalid;
            path = end == path.npos ? std::string_view{} : path.substr(end + 1);
            if (depth < parts.size()) {
                auto &expected = parts[depth++];
                if (part != expected && (!windows ||
                    CompareStringOrdinal(name.c_str(), -1, utf16(expected).c_str(), -1, TRUE) != CSTR_EQUAL))
                    throw mirror_error::missing;
                relative = path;
            }
        }
        if (mutate && relative.empty() && (!parts.empty() || drives))
            throw mirror_error::denied;
        if (depth < parts.size())
            return {{}, parts[depth]};
        std::string wire = "/" + std::string(relative);
        if (drives && wire.size() >= 2 && letter(wire[1]) && (wire.size() == 2 || wire[2] == '/'))
            wire.insert(2, 1, ':');
        return {std::move(wire), {}};
    }
};
} // namespace ssho
