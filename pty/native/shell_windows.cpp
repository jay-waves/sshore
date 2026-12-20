#include "session.hpp"
#include "command.hpp"
#include "environment.hpp"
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
result<wstr> resolve(const environment &env, const wstr &directory) {
    auto shell = env.get(L"SHELL");
    if (shell.empty()) shell = env.get(L"COMSPEC");
    if (shell.empty()) return wil::GetSystemDirectoryW<wstr>() + L"\\cmd.exe";
    fs::path program{shell};
    auto extensions = env.get(L"PATHEXT");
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
            base = env.get(L"=" + drive);
            if (base.empty()) base = drive + L"\\";
            program = program.relative_path();
        }
        auto path = find((base / program).lexically_normal());
        if (!path.empty()) return path;
    } else {
        auto path = env.get(L"PATH");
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

result<std::pair<wstr, wstr>> shell_command(const spawn_options &options, const environment &env,
                                        const wstr &directory) {
    TRY_VALUE(exe, resolve(env, directory));
    auto name = fs::path(exe).stem().native();
    const bool cmd = !_wcsicmp(name.c_str(), L"cmd");
    const bool pwsh = !_wcsicmp(name.c_str(), L"pwsh");
    const bool ps = pwsh || !_wcsicmp(name.c_str(), L"powershell");
    wstr line = L"\"" + exe + L"\"";
    if (!options.command.empty()) {
        auto dialect = cmd ? syntax::cmd : ps ? syntax::powershell : syntax::posix;
        TRY_VALUE(command, windows::wide(command_line(options.command, options.arguments, dialect)));
        if (cmd) line.append(L" /D /S /C \"").append(command).push_back(L'"');
        else if (ps) {
            command += L"; exit $LASTEXITCODE";
            TRY_VALUE(script, encoded(command));
            line.append(L" -NoProfile -EncodedCommand ").append(script);
        } else {
            line += L" -c";
            append_windows_arg(line, command);
        }
    } else if (options.no_profile) {
        if (cmd) line += L" /D";
        else if (ps) line += L" -NoProfile";
        else return std::unexpected(std::make_error_code(std::errc::not_supported));
    } else if (pwsh) {
        static const auto script = encoded(pwsh_integration);
        if (!script) return std::unexpected(script.error());
        line.append(L" -NoExit -EncodedCommand ").append(*script);
    }
    return std::pair{std::move(exe), std::move(line)};
}
} // namespace pty
