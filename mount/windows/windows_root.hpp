#pragma once

#include "types.hpp"
#include <algorithm>
#include <stdexcept>
#include <utility>

namespace ssho {
// Only the authenticated root selection accepts volume names. File requests
// remain relative to the opened export handle on every platform.
inline str windows_root(str name) {
    std::ranges::replace(name, '\\', '/');
    const auto invalid = [] { throw std::invalid_argument("Invalid Windows export root"); };
    if (name.empty() || name.contains('\0'))
        invalid();
    auto equal = [](str_view a, str_view b) {
        return std::ranges::equal(a, b, [](char x, char y) {
            return x == y || (x >= 'A' && x <= 'Z' && x + ('a' - 'A') == y);
        });
    };
    auto drive = [](str_view path) {
        return path.size() >= 2 && path[1] == ':' && (path[0] | 32) >= 'a' && (path[0] | 32) <= 'z';
    };
    if (equal(str_view(name).substr(0, 8), "//?/unc/"))
        name.replace(0, 8, "//");
    else if (name.starts_with("//?/")) {
        name.erase(0, 4);
        if (!drive(name))
            invalid();
    } else if (name.starts_with("/unc/"))
        name.replace(0, 5, "//");
    else if (name.starts_with('/') && !name.starts_with("//")) {
        const auto host = str_view(name).substr(1, name.find('/', 1) - 1);
        if (equal(host, "wsl$") || equal(host, "wsl.localhost"))
            name.insert(0, 1, '/');
        else if (drive(str_view(name).substr(1)))
            name.erase(0, 1);
        else
            invalid();
    }
    if (name.starts_with("//")) {
        auto rest = str_view(name).substr(2);
        for (int i = 0; i < 2; ++i) {
            auto part = rest.substr(0, rest.find('/'));
            if (part.empty() || part == "." || part == ".." || part.ends_with('.') ||
                part.ends_with(' ') || part.find_first_of("?:*\"<>|") != part.npos)
                invalid();
            rest.remove_prefix(std::min(part.size() + 1, rest.size()));
        }
    } else if (drive(name)) {
        if (name.size() == 2)
            name += '/';
        if (name[2] != '/')
            invalid();
    }
    if (name.find(':', drive(name) ? 2 : 0) != name.npos)
        invalid();
    return name;
}

inline str windows_wire_root(str name) {
    name = windows_root(std::move(name));
    while (name.ends_with('/'))
        name.pop_back();
    if (name.starts_with("//"))
        return "/unc/" + name.substr(2);
    if (name.size() < 2 || name[1] != ':')
        throw std::invalid_argument("Expected an absolute Windows root");
    return "/" + name;
}
} // namespace ssho
