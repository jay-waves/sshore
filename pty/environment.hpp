#pragma once

#include "types.hpp"
#include <utility>

namespace pty {
struct spawn_options;

class environment {
#ifdef _WIN32
    using string = ssho::wstr;
#else
    using string = ssho::str;
#endif
    using view = std::basic_string_view<string::value_type>;
    ssho::vec<string> entries;

public:
    static ssho::result<environment> inherit(const spawn_options &options);
    [[nodiscard]] view get(view key) const &;
    view get(view) const && = delete;
#ifdef _WIN32
    string block() const;
#else
    ssho::vec<char *> pointers(bool skip_env);
#endif
};

#ifdef _WIN32
ssho::result<std::pair<ssho::wstr, ssho::wstr>> shell_command(
    const spawn_options &, const environment &, const ssho::wstr &directory);
#endif
} // namespace pty
