#include "export_fs.hpp"
#include "export_host.hpp"
#include <libssh/sftp.h>
#include <algorithm>
#include <tuple>
#include <mbedtls/sha256.h>
#include "export_watch.hpp"
#include "mount_protocol.hpp"
#include <ios>
#include <condition_variable>
#include <mutex>
#include <thread>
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
class sha256 {
    mbedtls_sha256_context ctx{};
public:
    sha256() {
        mbedtls_sha256_init(&ctx);
    }
    sha256(const sha256 &) = delete;
    sha256 &operator=(const sha256 &) = delete;
    ~sha256() {
        mbedtls_sha256_free(&ctx);
    }

    void start() {
        if (mbedtls_sha256_starts(&ctx, 0) != 0)
            throw std::system_error(std::make_error_code(std::errc::io_error), "Cannot initialize SHA-256");
    }

    void update(const u8 *data, usize size) {
        if (mbedtls_sha256_update(&ctx, data, size) != 0)
            throw std::system_error(std::make_error_code(std::errc::io_error), "Cannot update SHA-256");
    }

    arr<u8, 32> finish() {
        arr<u8, 32> digest{};
        if (mbedtls_sha256_finish(&ctx, digest.data()) != 0)
            throw std::system_error(std::make_error_code(std::errc::io_error), "Cannot finish SHA-256");
        return digest;
    }
};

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

bool match_sha256(const fio::dir &root, const path &name, str_view expected) {
    auto f = open_file(root, name, access::read);
    auto before = version(f);
    const auto size = std::get<0>(before);
    sha256 hash;
    hash.start();
    vec<u8> block(128 * 1024);
    for (u64 offset = 0; offset < size;) {
        const auto length = std::min<u64>(block.size(), size - offset);
        auto n = f.read(offset, {reinterpret_cast<char *>(block.data()), length});
        if (!n) throw std::system_error(n.error());
        if (!*n) return false;
        hash.update(block.data(), *n);
        offset += *n;
    }
    const auto digest = hash.finish();
    if (str_view(reinterpret_cast<const char *>(digest.data()), digest.size()) != expected)
        return false;
    // A replacement can leave the original handle unchanged.
    return before == version(f) && before == version(open_file(root, name, access::inspect));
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
    owner h(CreateFileW(export_fs::root_path(path).c_str(), FILE_READ_ATTRIBUTES | FILE_TRAVERSE,
                        FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE,
                        nullptr, OPEN_EXISTING, FILE_FLAG_BACKUP_SEMANTICS, nullptr));
    if (!h) throw std::system_error(GetLastError(), std::system_category());
    FILE_BASIC_INFO info{};
    if (!GetFileInformationByHandleEx(h.get(), FileBasicInfo, &info, sizeof info))
        throw std::system_error(GetLastError(), std::system_category());
    if (!(info.FileAttributes & FILE_ATTRIBUTE_DIRECTORY))
        throw std::system_error(std::make_error_code(std::errc::not_a_directory));
    return dir(std::move(h));
}

fs::path dir::current_path() const {
    return wil::GetFinalPathNameByHandleW<std::wstring>(get());
}

u32 windows_mode(DWORD attributes) {
    if (attributes & FILE_ATTRIBUTE_DIRECTORY)
        return 0040777;
    return attributes & FILE_ATTRIBUTE_READONLY ? 0100444 : 0100666;
}

metadata handle::stat() const {
    BY_HANDLE_FILE_INFORMATION info{};
    if (!GetFileInformationByHandle(get(), &info))
        throw std::system_error(GetLastError(), std::system_category());
    auto seconds = [](FILETIME t) {
        return u32(((u64(t.dwHighDateTime) << 32) | t.dwLowDateTime) / 10000000 - 11644473600LL);
    };
    return {(u64(info.nFileSizeHigh) << 32) | info.nFileSizeLow, windows_mode(info.dwFileAttributes),
            seconds(info.ftLastAccessTime), seconds(info.ftLastWriteTime)};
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
    wistd::unique_ptr<FILE_FULL_DIR_INFO> batch;
    const FILE_FULL_DIR_INFO *next{};
    str utf8;

    state(const fio::dir &directory, bool filter) : handle(directory.get()), filter_root(filter) {}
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
                impl->batch = wil::GetFileInfo<FileFullDirectoryInfo>(impl->handle);
            } catch (const wil::ResultException &error) {
                throw_system_error(error);
            }
            impl->next = impl->batch.get();
            if (!impl->next) return {};
        }
        const auto &item = *impl->next;
        impl->next = item.NextEntryOffset ? reinterpret_cast<const FILE_FULL_DIR_INFO *>(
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
        return directory_entry{impl->utf8, u64(item.EndOfFile.QuadPart), fio::windows_mode(item.FileAttributes),
                               seconds(item.LastAccessTime), seconds(item.LastWriteTime)};
    }
}

void apply_attributes(fio::file &file, bool writable_handle, u32 flags, u32 options,
                      u32 mode, u32 atime, u32 mtime, u64 size) {
    wil::unique_hfile attributes;
    if (!writable_handle) {
        attributes.reset(ReOpenFile(file.get(), FILE_READ_ATTRIBUTES | FILE_WRITE_ATTRIBUTES,
                                    FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE, 0));
        if (!attributes)
            throw std::system_error(GetLastError(), std::system_category());
    }
    const HANDLE handle = writable_handle ? file.get() : attributes.get();
    FILE_BASIC_INFO info{};
    if ((flags & SSH_FILEXFER_ATTR_PERMISSIONS) || (options & (update::protect | update::unprotect))) {
        try {
            info = wil::GetFileInfo<FileBasicInfo>(handle);
        } catch (const wil::ResultException &error) {
            throw_system_error(error);
        }
        DWORD attrs = info.FileAttributes;
        info = {};
        if (!(attrs & FILE_ATTRIBUTE_DIRECTORY)) {
            attrs &= ~(FILE_ATTRIBUTE_NORMAL | FILE_ATTRIBUTE_READONLY);
            if ((options & update::protect) || (!(options & update::unprotect) && !(mode & 0222)))
                attrs |= FILE_ATTRIBUTE_READONLY;
            info.FileAttributes = attrs ? attrs : FILE_ATTRIBUTE_NORMAL;
        }
    }
    if (flags & SSH_FILEXFER_ATTR_SIZE) {
        file.resize(size);
        // Windows can defer the automatic timestamp update until handle close.
        FILETIME now;
        GetSystemTimeAsFileTime(&now);
        info.LastWriteTime = {now.dwLowDateTime, static_cast<LONG>(now.dwHighDateTime)};
    }
    if (flags & SSH_FILEXFER_ATTR_ACMODTIME) {
        if (!(options & update::omit_access))
            info.LastAccessTime.QuadPart = (atime + 11644473600LL) * 10000000;
        if (!(options & update::omit_write))
            info.LastWriteTime.QuadPart = (mtime + 11644473600LL) * 10000000;
    }
    if ((info.FileAttributes || info.LastWriteTime.QuadPart || info.LastAccessTime.QuadPart) &&
        !SetFileInformationByHandle(handle, FileBasicInfo, &info, sizeof info))
        throw std::system_error(GetLastError(), std::system_category());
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

selected_root select_root(const export_fs::path &path) {
    auto root = fio::dir::open(path);
    auto name = wire_path(root.current_path());
    return {std::move(root), "windows", std::move(name)};
}

opt<str> read_link(const fio::dir &, const export_fs::path &) { return {}; }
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
using namespace std::chrono_literals;


struct changes {
    bool reset{};
    vec<str> paths;

    void add(const str &name) {
        if (!reset && std::ranges::find(paths, name) == paths.end())
            paths.push_back(name);
    }
};

// Each directory has one outstanding read. Keep the OVERLAPPED and its buffer
// at stable addresses until cancellation has completed.
class subscription {
    wil::unique_hfile handle;
    OVERLAPPED pending{};
    alignas(DWORD) arr<std::byte, 16384> buffer;

    bool arm() {
        pending = {};
        constexpr DWORD filter = FILE_NOTIFY_CHANGE_FILE_NAME | FILE_NOTIFY_CHANGE_DIR_NAME |
            FILE_NOTIFY_CHANGE_ATTRIBUTES | FILE_NOTIFY_CHANGE_SIZE | FILE_NOTIFY_CHANGE_LAST_WRITE;
        return ReadDirectoryChangesW(handle.get(), buffer.data(), DWORD(buffer.size()), FALSE,
                                     filter, nullptr, &pending, nullptr) != FALSE;
    }
public:
    explicit subscription(const fio::dir &dir) {
        handle = open_child(dir, ".", access::watch, creation::open_existing);
        if (!arm())
            throw std::system_error(GetLastError(), std::system_category());
    }
    ~subscription() {
        CancelIoEx(handle.get(), &pending);
        DWORD ignored{};
        GetOverlappedResult(handle.get(), &pending, &ignored, TRUE);
    }
    bool collect(const str &name, changes &batch) {
        DWORD size{};
        if (!GetOverlappedResult(handle.get(), &pending, &size, FALSE))
            return GetLastError() == ERROR_IO_INCOMPLETE;
        if (!size)
            batch.reset = true;
        for (DWORD offset = 0; offset < size;) {
            const auto &event = *reinterpret_cast<const FILE_NOTIFY_INFORMATION *>(buffer.data() + offset);
            if (event.Action == FILE_ACTION_REMOVED || event.Action == FILE_ACTION_RENAMED_OLD_NAME)
                batch.reset = true;
            if (!event.NextEntryOffset)
                break;
            offset += event.NextEntryOffset;
        }
        batch.add(name);
        return arm();
    }
};
} // namespace

struct directory_watches::state {
    std::mutex mutex;
    std::condition_variable_any wake;
    hash_map<str, box<subscription>> watches;
    notify send;
    std::jthread reader;

    explicit state(notify fn) : send(fn), reader([this](std::stop_token stop) { run(stop); }) {}

    void replace(fio::dir dir, str name, str_view remove) {
        std::lock_guard lock(mutex);
        if (!remove.empty())
            watches.erase(str(remove));
        if (watches.size() >= watch_limit && !watches.contains(name))
            throw std::system_error(std::make_error_code(std::errc::no_buffer_space));
        watches.insert_or_assign(name, std::make_unique<subscription>(dir));
        wake.notify_one();
    }

    changes collect() {
        changes batch;
        std::erase_if(watches, [&](const auto &entry) {
            if (entry.second->collect(entry.first, batch))
                return false;
            batch.reset = true;
            return true;
        });
        return batch;
    }

    void run(std::stop_token stop) {
        std::unique_lock lock(mutex);
        while (!stop.stop_requested()) {
            if (!wake.wait(lock, stop, [&] { return !watches.empty(); }))
                break;
            wake.wait_for(lock, stop, 50ms, [] { return false; });
            if (stop.stop_requested())
                break;
            auto batch = collect();
            lock.unlock();
            try {
                if (batch.reset)
                    send({});
                else
                    for (const auto &dir : batch.paths)
                        send(dir);
            } catch (const std::ios_base::failure &) {
                return;
            }
            lock.lock();
        }
    }
};

directory_watches::directory_watches(notify fn) : impl(std::make_unique<state>(fn)) {}
directory_watches::~directory_watches() = default;
void directory_watches::replace(fio::dir dir, str name, str_view remove) {
    impl->replace(std::move(dir), std::move(name), remove);
}
} // namespace ssho::export_fs
