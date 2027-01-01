#include <windows.h>
#include "export_fs.hpp"
#include <algorithm>
#include <tuple>
#include "export_digest.hpp"
#include "export_watch.hpp"
#include "mount_protocol.hpp"
#include <ios>
#include <boost/capy/ex/run.hpp>
#include <boost/capy/ex/this_coro.hpp>
#include <boost/corosio/win_object_handle.hpp>
#include "export_platform.hpp"
#include "windows_root.hpp"
#include <cstdlib>
#include <stdexcept>
#include <fcntl.h>
#include <io.h>
#include <wil/filesystem.h>
#include <wil/resource.h>
#include <wil/stl.h>

namespace ssho::export_fs {
namespace {
auto version(const fio::file &f) {
    BY_HANDLE_FILE_INFORMATION st{};
    FILE_BASIC_INFO times{};
    if (!GetFileInformationByHandle(f.get(), &st) ||
        !GetFileInformationByHandleEx(f.get(), FileBasicInfo, &times, sizeof times))
        throw std::system_error(GetLastError(), std::system_category());
    return std::tuple{(u64(st.nFileSizeHigh) << 32) | st.nFileSizeLow,
                      st.nFileIndexHigh, st.nFileIndexLow, times.LastWriteTime.QuadPart,
                      times.ChangeTime.QuadPart};
}
} // namespace

bool match_sha256(const fio::path_handle &root, const path &name, str_view expected) {
    return match_digest(root, name, expected, version);
}

path root_path(const path &input) {
    auto absolute = fs::absolute(input);
    if (absolute.native().size() < MAX_PATH || absolute.native().starts_with(L"\\\\?\\") ||
        absolute.native().starts_with(L"\\\\.\\"))
        return input;
    // Extended paths bypass Win32 slash and dot normalization.
    auto name = absolute.lexically_normal().make_preferred().native();
    if (name.starts_with(L"\\\\"))
        return L"\\\\?\\UNC\\" + name.substr(2);
    return L"\\\\?\\" + name;
}
} // namespace ssho::export_fs

namespace ssho::fio {
dir dir::open(const fs::path &path) {
    wil::unique_hfile h(CreateFileW(export_fs::root_path(path).c_str(),
        FILE_READ_ATTRIBUTES | FILE_TRAVERSE, FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE,
        nullptr, OPEN_EXISTING, FILE_FLAG_BACKUP_SEMANTICS, nullptr));
    if (!h) throw std::system_error(GetLastError(), std::system_category());
    FILE_BASIC_INFO info{};
    if (!GetFileInformationByHandleEx(h.get(), FileBasicInfo, &info, sizeof info))
        throw std::system_error(GetLastError(), std::system_category());
    if (!(info.FileAttributes & FILE_ATTRIBUTE_DIRECTORY))
        throw std::system_error(errors::not_a_directory);
    return dir(owner(h.release()));
}

fs::path dir::current_path() const {
    return wil::GetFinalPathNameByHandleW<std::wstring>(get());
}

u32 windows_mode(DWORD attributes) {
    if (attributes & FILE_ATTRIBUTE_DIRECTORY)
        return 0040777;
    return attributes & FILE_ATTRIBUTE_READONLY ? 0100444 : 0100666;
}

metadata fd::stat() const {
    BY_HANDLE_FILE_INFORMATION info{};
    if (!GetFileInformationByHandle(get(), &info))
        throw std::system_error(GetLastError(), std::system_category());
    auto seconds = [](FILETIME t) {
        return u32(((u64(t.dwHighDateTime) << 32) | t.dwLowDateTime) / 10000000 - 11644473600LL);
    };
    return {(u64(info.nFileSizeHigh) << 32) | info.nFileSizeLow, windows_mode(info.dwFileAttributes),
            seconds(info.ftLastAccessTime), seconds(info.ftLastWriteTime),
            object_id(windows_mode(info.dwFileAttributes), info.dwVolumeSerialNumber,
                      (u64(info.nFileIndexHigh) << 32) | info.nFileIndexLow,
                      (u64(info.ftLastWriteTime.dwHighDateTime) << 32) | info.ftLastWriteTime.dwLowDateTime)};
}
} // namespace ssho::fio

namespace ssho::export_server {
namespace {
[[noreturn]] void throw_system_error(const wil::ResultException &error) {
    throw std::system_error(HRESULT_CODE(error.GetErrorCode()), std::system_category());
}

bool hidden_root_name(wstr_view name) {
    auto equal = [&](const wchar_t *reserved) {
        return CompareStringOrdinal(name.data(), int(name.size()), reserved, -1, TRUE) == CSTR_EQUAL;
    };
    return equal(L"n") || equal(L".ssho");
}

}

struct directory_cursor::state {
    HANDLE handle; // Borrowed from the owning directory for the cursor lifetime.
    bool filter_root;
    wistd::unique_ptr<FILE_ID_BOTH_DIR_INFO> batch;
    const FILE_ID_BOTH_DIR_INFO *next{};
    str utf8;

    DWORD volume{};
    state(const fio::dir &directory, bool filter) : handle(directory.get()), filter_root(filter) {
        BY_HANDLE_FILE_INFORMATION info{};
        if (!GetFileInformationByHandle(handle, &info))
            throw std::system_error(GetLastError(), std::system_category());
        volume = info.dwVolumeSerialNumber;
    }
};

directory_cursor::directory_cursor(const fio::dir &directory, bool filter_root)
    : impl(std::make_unique<state>(directory, filter_root)) {}
directory_cursor::~directory_cursor() = default;
directory_cursor::directory_cursor(directory_cursor &&) noexcept = default;
directory_cursor &directory_cursor::operator=(directory_cursor &&) noexcept = default;

opt<directory_entry> directory_cursor::next() {
    for (;;) {
        if (!impl->next) {
            try {
                impl->batch = wil::GetFileInfo<FileIdBothDirectoryInfo>(impl->handle);
            } catch (const wil::ResultException &error) {
                throw_system_error(error);
            }
            impl->next = impl->batch.get();
            if (!impl->next) return {};
        }
        const auto &item = *impl->next;
        impl->next = item.NextEntryOffset ? reinterpret_cast<const FILE_ID_BOTH_DIR_INFO *>(
            reinterpret_cast<const char *>(&item) + item.NextEntryOffset) : nullptr;
        wstr_view name(item.FileName, item.FileNameLength / sizeof(wchar_t));
        if (name == L"." || name == L".." || (impl->filter_root && hidden_root_name(name)) ||
            (item.FileAttributes & FILE_ATTRIBUTE_REPARSE_POINT))
            continue;
        // Each UTF-16 code unit needs at most three UTF-8 bytes.
        impl->utf8.resize_and_overwrite(3 * name.size(), [&](char *dst, usize cap) noexcept {
            return WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, name.data(), int(name.size()),
                                       dst, int(cap), nullptr, nullptr);
        });
        if (impl->utf8.empty()) throw std::system_error(GetLastError(), std::system_category());
        auto seconds = [](LARGE_INTEGER time) {
            return u32(time.QuadPart / 10000000 - 11644473600LL);
        };
        const auto mode = fio::windows_mode(item.FileAttributes);
        return directory_entry{impl->utf8, {u64(item.EndOfFile.QuadPart), mode,
            seconds(item.LastAccessTime), seconds(item.LastWriteTime),
            fio::object_id(mode, impl->volume, u64(item.FileId.QuadPart), u64(item.LastWriteTime.QuadPart))}};
    }
}

bool management_name(const export_fs::path &name) { return hidden_root_name(name.native()); }
bool management_alias(const export_fs::path &name) { return name.native().contains(L'~'); }

str wire_path(const export_fs::path &path) {
    auto bytes = path.u8string();
    return windows_wire_root(str(reinterpret_cast<const char *>(bytes.data()), bytes.size()));
}

} // namespace ssho::export_server

namespace ssho::export_host {
str host_name() {
    wchar_t name[256]{};
    DWORD size = DWORD(std::size(name));
    if (!GetComputerNameExW(ComputerNameDnsHostname, name, &size))
        throw std::runtime_error("Cannot identify export host");
    auto bytes = export_fs::path(std::wstring_view(name, size)).u8string();
    return {reinterpret_cast<const char *>(bytes.data()), bytes.size()};
}

export_fs::path login_home() {
    auto home = wil::TryGetEnvironmentVariableW(L"USERPROFILE");
    if (!home || !export_fs::path(home.get()).is_absolute())
        throw std::runtime_error("Missing login home");
    return fs::canonical(home.get());
}
void configure_stdio() {
    _setmode(_fileno(stdin), _O_BINARY);
    _setmode(_fileno(stdout), _O_BINARY);
}
} // namespace ssho::export_host

namespace ssho::export_server {
export_fs::path requested_root(str_view name, const export_fs::path &home) {
    if (name == "~")
        return home;
    if (name.starts_with("~/")) {
        name.remove_prefix(2);
        while (name.starts_with('/'))
            name.remove_prefix(1);
        export_fs::path child(std::u8string_view(reinterpret_cast<const char8_t *>(name.data()), name.size()));
        if (child.has_root_path())
            throw std::invalid_argument("Invalid home-relative path");
        return home / child;
    }
    auto normalized = windows_root(str(name));
    export_fs::path path(std::u8string_view(reinterpret_cast<const char8_t *>(normalized.data()), normalized.size()));
    if (path.is_absolute())
        return path;
    if (path.has_root_path())
        throw std::invalid_argument("Expected an absolute drive or share");
    return home / path;
}

selected_root select_root(str_view request, const export_fs::path &home) {
    if (request == "/") {
        const auto mask = GetLogicalDrives();
        if (!mask)
            throw std::system_error(GetLastError(), std::system_category());
        // The login volume supplies capacity information for the virtual root.
        selected_root selected{fio::dir::open(home), "windows", "/"};
        for (char drive = 'a'; drive <= 'z'; ++drive)
            if (mask & (1u << (drive - 'a')))
                selected.drives.try_emplace(drive);
        return selected;
    }
    auto path = requested_root(request, home);
    auto root = fio::dir::open(path);
    auto name = wire_path(root.current_path());
    return {std::move(root), "windows", std::move(name)};
}

opt<str> read_link(const fio::path_handle &, const export_fs::path &) { return {}; }
bool supports_readlink() { return false; }
} // namespace ssho::export_server

int wmain(int argc, wchar_t **argv) {
    ssho::vec<ssho::str> arguments;
    ssho::vec<const char *> pointers;
    arguments.reserve(argc);
    pointers.reserve(argc + 1);
    for (int i = 0; i < argc; ++i) {
        auto bytes = ssho::export_fs::path(argv[i]).u8string();
        arguments.emplace_back(reinterpret_cast<const char *>(bytes.data()), bytes.size());
    }
    for (const auto &argument : arguments)
        pointers.push_back(argument.c_str());
    pointers.push_back(nullptr);
    return ssho::export_host::run(argc, pointers.data());
}



namespace ssho::export_fs {
namespace {
struct subscription final : directory_watch {
    fio::owner handle;
    csio::win_object_handle event;
    OVERLAPPED pending{};
    alignas(DWORD) arr<octet, 16384> buffer;
    bool armed{};

    subscription(csio::io_context &ctx, const fio::dir &dir)
        : handle(fio::open_child(dir, ".", fio::access::watch, fio::creation::open_existing)),
          event(ctx) {
        fio::owner signal(CreateEventW(nullptr, TRUE, FALSE, nullptr));
        if (!signal) throw std::system_error(GetLastError(), std::system_category());
        if (auto ec = event.assign(reinterpret_cast<std::uintptr_t>(signal.get())))
            throw std::system_error(ec);
        signal.release();
        arm();
    }

    void arm() {
        pending = {};
        pending.hEvent = reinterpret_cast<HANDLE>(event.native_handle());
        ResetEvent(pending.hEvent);
        constexpr DWORD filter = FILE_NOTIFY_CHANGE_FILE_NAME | FILE_NOTIFY_CHANGE_DIR_NAME |
            FILE_NOTIFY_CHANGE_ATTRIBUTES | FILE_NOTIFY_CHANGE_SIZE | FILE_NOTIFY_CHANGE_LAST_WRITE;
        if (!ReadDirectoryChangesW(handle.get(), buffer.data(), DWORD(buffer.size()), FALSE,
                                   filter, nullptr, &pending, nullptr))
            throw std::system_error(GetLastError(), std::system_category());
        armed = true;
    }

    task<bool> complete() {
        auto [ec] = co_await event.wait();
        if (ec) throw std::system_error(ec);
        armed = false;
        DWORD size{};
        if (!GetOverlappedResult(handle.get(), &pending, &size, FALSE))
            throw std::system_error(GetLastError(), std::system_category());
        if (!size) co_return true;
        for (DWORD offset = 0; offset < size;) {
            const auto &entry = *reinterpret_cast<const FILE_NOTIFY_INFORMATION *>(buffer.data() + offset);
            if (entry.Action == FILE_ACTION_REMOVED || entry.Action == FILE_ACTION_RENAMED_OLD_NAME)
                co_return true;
            if (!entry.NextEntryOffset) break;
            offset += entry.NextEntryOffset;
        }
        co_return false;
    }

    task<bool> next() override {
        if (!armed) arm();
        auto token = co_await capy::this_coro::stop_token;
        // Drain cancellation before releasing OVERLAPPED or its buffer.
        std::stop_callback cancel(token, [this]() noexcept { CancelIoEx(handle.get(), &pending); });
        co_return co_await capy::run(std::stop_token{})(complete());
    }
};
} // namespace

watch_factory monitor(csio::io_context &ctx, std::stop_token) {
    return [&ctx](fio::dir dir) { return std::make_unique<subscription>(ctx, dir); };
}
} // namespace ssho::export_fs
