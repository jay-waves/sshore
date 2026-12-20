#include "session.hpp"
#include <filesystem>
#include <cctype>
#ifdef _WIN32
#include <windows.h>
#include <wil/resource.h>
#else
#include <unistd.h>
#endif

using namespace ssho;

namespace pty {
result<void> prepare_environment(spawn_options &options) {
    const auto invalid = std::unexpected(std::make_error_code(std::errc::invalid_argument));
    if (!options.directory.empty()) {
        const auto &dir = options.directory;
        if (dir.size() > 4096 || dir.find_first_of("\r\n") != str::npos) return invalid;
        auto path = std::filesystem::u8path(dir);
        auto relative = path.generic_u8string();
        if (!path.is_absolute() && !relative.starts_with(u8"./") && !relative.starts_with(u8"../"))
            return invalid;
        error_code ec;
        auto absolute = std::filesystem::absolute(path, ec).lexically_normal();
        if (ec) return std::unexpected(ec);
        auto utf8 = absolute.u8string();
        options.directory.assign(reinterpret_cast<const char *>(utf8.data()), utf8.size());
    }

    auto &entries = options.environment.emplace();
    const bool hosted = !options.hosted_executable.empty();
    str path;
    auto inherit = [&](str entry) {
        auto split = entry.find('=', entry.starts_with('=') ? 1 : 0);
        if (split == str::npos) return;
        auto key = entry.substr(0, split);
        auto upper = key;
        for (auto &c : upper) c = static_cast<char>(std::toupper(static_cast<unsigned char>(c)));
        for (auto managed : {"SSHO", "SSHORE", "SSHO_ID", "SSHORE_ID", "SSHO_HOME", "SSHORE_HOME",
                             "SSHO_STATE_DIR", "SSHORE_STATE_DIR"})
            if (upper == managed) return;
#ifdef _WIN32
        key = upper;
#endif
        if (key == "TERM") return;
        if (!hosted && (key == "SSH_CONNECTION" || key == "SSH_CLIENT" || key == "SSH_TTY")) return;
        if (hosted && key == "PATH") {
            path = entry.substr(split + 1);
            return;
        }
        entries.push_back(std::move(entry));
    };
#ifdef _WIN32
    wil::unique_environstrings_ptr block{GetEnvironmentStringsW()};
    if (!block) return std::unexpected(error_code(GetLastError(), std::system_category()));
    for (auto p = block.get(); *p; p += wcslen(p) + 1) {
        int len = WideCharToMultiByte(CP_UTF8, 0, p, -1, nullptr, 0, nullptr, nullptr);
        str entry(len, '\0');
        if (!WideCharToMultiByte(CP_UTF8, 0, p, -1, entry.data(), len, nullptr, nullptr))
            return std::unexpected(error_code(GetLastError(), std::system_category()));
        entry.pop_back();
        inherit(std::move(entry));
    }
    constexpr char separator = ';';
    entries.push_back("TERM=" + options.term);
#else
    for (auto p = environ; *p; ++p) inherit(*p);
    constexpr char separator = ':';
#endif
    if (hosted) {
        auto exe = std::filesystem::u8path(options.hosted_executable);
        if (!exe.is_absolute()) return invalid;
        auto parent = exe.parent_path().u8string();
        str prefix(reinterpret_cast<const char *>(parent.data()), parent.size());
        entries.push_back("PATH=" + prefix + (path.empty() ? str{} : separator + path));
    }
    if (!options.task_id.empty()) entries.push_back("SSHO_ID=" + options.task_id);
    if (!options.home.empty()) entries.push_back("SSHO_HOME=" + options.home);
    return {};
}
} // namespace pty
