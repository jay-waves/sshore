#pragma once

#include "types.hpp"

namespace pty {
enum class syntax { posix, powershell, cmd };

// The command is shell source. Quote additional operands for the target shell.
constexpr void append_word(ssho::str &out, ssho::str_view word, syntax shell = syntax::posix) {
    if (!out.empty()) out += ' ';
    if (shell == syntax::cmd && !word.empty() &&
        word.find_first_of(" \t\"&|<>^()") == word.npos) {
        out += word;
        return;
    }
    const char quote = shell == syntax::cmd ? '"' : '\'';
    out += quote;
    for (auto c : word) {
        if (c != quote) out += c;
        else if (shell == syntax::posix) out += "'\\''";
        else if (shell == syntax::powershell) out += "''";
        else out += "\\\"";
    }
    out += quote;
}

constexpr ssho::str command_line(ssho::str command, std::span<const ssho::str> args,
                                  syntax shell = syntax::posix) {
    auto length = command.size();
    for (const auto &arg : args) length += arg.size() + 3;
    command.reserve(length);
    for (const auto &arg : args) append_word(command, arg, shell);
    return command;
}

// CreateProcess parses a different layer of quoting around the shell's -c argument.
constexpr void append_windows_arg(ssho::wstr &out, ssho::wstr_view word) {
    out += L" \"";
    ssho::usize slashes{};
    for (auto c : word) {
        if (c == L'\\') { ++slashes; continue; }
        out.append(c == L'"' ? 2 * slashes + 1 : slashes, L'\\');
        slashes = 0;
        out += c;
    }
    out.append(2 * slashes, L'\\');
    out += L'"';
}

static_assert([] consteval {
    ssho::str text;
    append_word(text, "");
    append_word(text, "a'b");
    append_word(text, "a'b", syntax::powershell);
    append_word(text, "a b", syntax::cmd);
    ssho::wstr arg;
    append_windows_arg(arg, L"x\\");
    return text == "'' 'a'\\''b' 'a''b' \"a b\"" && arg == L" \"x\\\\\"";
}());
} // namespace pty
