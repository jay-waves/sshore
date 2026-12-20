#include "session.hpp"
#include "try.hpp"
#include "windows/text.hpp"
#include "pwsh.hpp"
#include <windows.h>
#include <wincrypt.h>
#include <wil/stl.h>
#include <wil/win32_helpers.h>
#include <filesystem>
#include <ranges>

using namespace ssho;
namespace fs = std::filesystem;

namespace pty {
namespace {
wstr variable(const spawn_options &options, const wchar_t *key) {
    if (!options.environment) return {};
    for (const auto &entry : *options.environment | std::views::reverse) {
        auto split = entry.find('=', entry.starts_with('=') ? 1 : 0);
        if (split == str::npos || split != wcslen(key)) continue;
        auto name = windows::wide(str_view(entry).substr(0, split));
        if (name && !_wcsicmp(name->c_str(), key))
            return windows::wide(str_view(entry).substr(split + 1)).value_or(L"");
    }
    return {};
}

result<wstr> resolve(const spawn_options &options, const wstr &directory) {
    auto shell = variable(options, L"SHELL");
    if (shell.empty()) shell = variable(options, L"COMSPEC");
    if (shell.empty()) return wil::GetSystemDirectoryW<wstr>() + L"\\cmd.exe";
    fs::path program(shell);
    auto extensions = variable(options, L"PATHEXT");
    if (extensions.empty()) extensions = L".COM;.EXE;.BAT;.CMD";
    auto find = [&](const fs::path &path) -> wstr {
        error_code ec;
        if (path.has_extension() && fs::is_regular_file(path, ec)) return path.native();
        for (auto part : extensions | std::views::split(L';')) {
            if (part.empty()) continue;
            wstr candidate = path.native();
            if (part.front() != L'.') candidate += L'.';
            candidate.append(part.begin(), part.end());
            if (fs::is_regular_file(candidate, ec)) return candidate;
        }
        return {};
    };
    if (program.has_parent_path() || program.has_root_name()) {
        fs::path base = directory.empty() ? fs::current_path() : fs::path(directory);
        if (program.has_root_name() && !program.is_absolute() &&
            _wcsicmp(program.root_name().c_str(), base.root_name().c_str())) {
            auto drive = program.root_name().native();
            base = variable(options, (L"=" + drive).c_str());
            if (base.empty()) base = drive + L"\\";
            program = program.relative_path();
        }
        auto path = find((base / program).lexically_normal());
        if (!path.empty()) return path;
    } else {
        auto path = variable(options, L"PATH");
        for (auto part : path | std::views::split(L';')) {
            if (part.empty()) continue;
            fs::path dir(wstr(part.begin(), part.end()));
            auto match = find(fs::path(directory) / dir / program);
            if (match.empty()) continue;
            if (!dir.is_absolute()) return std::unexpected(std::make_error_code(std::errc::permission_denied));
            return match;
        }
    }
    return std::unexpected(std::make_error_code(std::errc::no_such_file_or_directory));
}

result<wstr> encoded(wstr_view script) {
    constexpr DWORD flags = CRYPT_STRING_BASE64 | CRYPT_STRING_NOCRLF;
    auto bytes = reinterpret_cast<const BYTE *>(script.data());
    auto size = static_cast<DWORD>(script.size() * sizeof(wchar_t));
    DWORD count{};
    if (!CryptBinaryToStringW(bytes, size, flags, nullptr, &count))
        return std::unexpected(error_code(GetLastError(), std::system_category()));
    wstr text(count, L'\0');
    if (!CryptBinaryToStringW(bytes, size, flags, text.data(), &count))
        return std::unexpected(error_code(GetLastError(), std::system_category()));
    text.resize(count);
    return text;
}
}

result<std::pair<wstr, wstr>> shell_command(const spawn_options &options, const wstr &directory) {
    TRY_VALUE(exe, resolve(options, directory));
    auto name = fs::path(exe).stem().native();
    const bool cmd = !_wcsicmp(name.c_str(), L"cmd");
    const bool pwsh = !_wcsicmp(name.c_str(), L"pwsh");
    const bool ps = pwsh || !_wcsicmp(name.c_str(), L"powershell");
    wstr line = L"\"" + exe + L"\"";
    if (!options.command.empty()) {
        TRY_VALUE(command, windows::wide(options.command));
        for (const auto &arg : options.arguments) {
            TRY_VALUE(word, arg.empty() ? wstr{} : windows::wide(arg));
            if (cmd) {
                if (!word.empty() && word.find_first_of(L" \t\"&|<>^()") == wstr::npos) {
                    command += L" " + word;
                    continue;
                }
                command += L" \"";
                for (auto c : word) {
                    if (c == L'"') command += L'\\';
                    command += c;
                }
                command += L'"';
            } else {
                command += L" '";
                for (auto c : word) {
                    if (c == L'\'') command += ps ? L"''" : L"'\\''";
                    else command += c;
                }
                command += L'\'';
            }
        }
        if (cmd) line += L" /D /S /C \"" + command + L"\"";
        else if (ps) {
            TRY_VALUE(script, encoded(command + L"; exit $LASTEXITCODE"));
            line += L" -NoProfile -EncodedCommand " + script;
        } else {
            // Quote the whole -c operand using Windows argv backslash rules.
            line += L" -c \"";
            size_t slashes{};
            for (auto c : command) {
                if (c == L'\\') { ++slashes; continue; }
                line.append(c == L'"' ? 2 * slashes + 1 : slashes, L'\\');
                slashes = 0;
                line += c;
            }
            line.append(2 * slashes, L'\\');
            line += L'"';
        }
    } else if (options.no_profile) {
        if (cmd) line += L" /D";
        else if (ps) line += L" -NoProfile";
        else return std::unexpected(std::make_error_code(std::errc::not_supported));
    } else if (pwsh) {
        TRY_VALUE(script, encoded(pwsh_integration));
        line += L" -NoExit -EncodedCommand " + script;
    }
    return std::pair{std::move(exe), std::move(line)};
}
} // namespace pty
