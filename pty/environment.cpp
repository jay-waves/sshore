#include "session.hpp"
#include "environment.hpp"
#include "try.hpp"
#include <algorithm>
#include <ranges>
#include <filesystem>
#ifdef _WIN32
#include <windows.h>
#include "windows/text.hpp"
#include <wil/resource.h>
#include <wil/stl.h>
#include <wil/win32_helpers.h>
#else
#include <unistd.h>
#ifdef __APPLE__
#include <crt_externs.h>
#endif
#endif

using namespace ssho;

namespace pty {
result<void> prepare_directory(spawn_options &options) {
    const auto invalid = unexpected_error(std::errc::invalid_argument);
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

    return {};
}

namespace {
constexpr auto managed = std::to_array<str_view>({
    "SSHO", "SSHORE", "SSHO_ID", "SSHORE_ID", "SSHO_HOME", "SSHORE_HOME",
    "SSHO_STATE_DIR", "SSHORE_STATE_DIR", "SSHO_WORKER_KEYS"
});

constexpr bool matches(auto key, str_view name, bool fold = false) {
    return std::ranges::equal(key, name, [fold](auto c, char expected) {
        if (fold && c >= 'a' && c <= 'z') c -= 'a' - 'A';
        return c == expected;
    });
}

constexpr auto split_entry(auto entry) {
    // Windows also stores drive directories as =C:=C:\path.
    auto split = entry.find('=', entry.starts_with('=') ? 1 : 0);
    return std::pair{entry.substr(0, split), entry.substr(split == entry.npos ? entry.size() : split + 1)};
}

#ifdef _WIN32
int compare(wstr_view a, wstr_view b) {
    return CompareStringOrdinal(a.data(), static_cast<int>(a.size()),
                                b.data(), static_cast<int>(b.size()), TRUE);
}
#endif
} // namespace

environment::view environment::get(view key) const & {
    for (const auto &entry : entries | std::views::reverse) {
        auto [name, value] = split_entry(view(entry));
#ifdef _WIN32
        if (compare(name, key) == CSTR_EQUAL) return value;
#else
        if (name == key) return value;
#endif
    }
    return {};
}

result<environment> environment::inherit(const spawn_options &options) {
    environment env;
    const bool hosted = !options.hosted_executable.empty();
    view path;
#ifdef _WIN32
    constexpr bool fold = true;
    constexpr auto separator = L';';
    wil::unique_environstrings_ptr block{GetEnvironmentStringsW()};
    if (!block) return std::unexpected(error_code(GetLastError(), std::system_category()));
#else
    constexpr bool fold = false;
    constexpr auto separator = ':';
#endif
    auto inherit_entry = [&](view entry) {
        auto [key, value] = split_entry(entry);
        if (std::ranges::any_of(managed, [&](auto name) { return matches(key, name, true); })) return;
        auto is = [&](str_view name) { return matches(key, name, fold); };
        if (is("TERM") || (!hosted && (is("SSH_CONNECTION") || is("SSH_CLIENT") || is("SSH_TTY")))) return;
        if (hosted && is("PATH")) path = value;
        else env.entries.emplace_back(entry);
    };
#ifdef _WIN32
    for (auto p = block.get(); *p;) {
        view entry(p);
        inherit_entry(entry);
        p += entry.size() + 1;
    }
    if (env.get(L"SYSTEMROOT").empty()) env.entries.push_back(L"SYSTEMROOT=" + wil::GetWindowsDirectoryW<wstr>());
#else
#ifdef __APPLE__
    auto inherited = *_NSGetEnviron();
#else
    auto inherited = environ;
#endif
    for (auto p = inherited; *p; ++p) inherit_entry(*p);
#endif
    if (hosted) {
        auto exe = std::filesystem::u8path(options.hosted_executable);
        if (!exe.is_absolute()) return unexpected_error(std::errc::invalid_argument);
        auto prefix = exe.parent_path().native();
        if (!path.empty()) prefix.append(1, separator).append(path);
#ifdef _WIN32
        env.entries.push_back(L"PATH=" + std::move(prefix));
#else
        env.entries.push_back("PATH=" + std::move(prefix));
#endif
    }
    auto set = [&](str entry) -> result<void> {
#ifdef _WIN32
        TRY_VALUE(value, windows::wide(entry));
        env.entries.push_back(std::move(value));
#else
        env.entries.push_back(std::move(entry));
#endif
        return {};
    };
    TRY(set("TERM=" + options.term));
    if (!options.task_id.empty()) TRY(set("SSHO_ID=" + options.task_id));
    if (!options.home.empty()) TRY(set("SSHO_HOME=" + options.home));
#ifdef _WIN32
    auto key = [](view entry) { return split_entry(entry).first; };
    // Reverse first so the last definition wins for case-insensitive duplicates.
    std::ranges::reverse(env.entries);
    std::ranges::stable_sort(env.entries, [](view a, view b) { return compare(a, b) == CSTR_LESS_THAN; }, key);
    auto duplicate = std::ranges::unique(env.entries, [](view a, view b) { return compare(a, b) == CSTR_EQUAL; }, key);
    env.entries.erase(duplicate.begin(), duplicate.end());
#endif
    return env;
}

#ifdef _WIN32
wstr environment::block() const {
    wstr result;
    usize length{};
    for (const auto &entry : entries) length += entry.size() + 1;
    result.reserve(length);
    for (const auto &entry : entries) result.append(entry).push_back(L'\0');
    return result; // wstring supplies the final NUL.
}
#else
vec<char *> environment::pointers(bool skip_env) {
    vec<char *> result;
    result.reserve(entries.size() + 1);
    for (auto &entry : entries)
        if (!skip_env || !entry.starts_with("ENV=")) result.push_back(entry.data());
    result.push_back(nullptr);
    return result;
}
#endif
} // namespace pty
