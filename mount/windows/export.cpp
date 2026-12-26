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

auto version(const file &f) {
    using want = io::stat_t::want;
    io::stat_t st(f, want::ino | want::size | want::mtim | want::ctim);
    return std::tuple{st.st_size, st.st_ino, st.st_mtim, st.st_ctim};
}
} // namespace

bool match_sha256(const base &root, const path &name, str_view expected) {
    auto f = open_file(root, name, access::read);
    auto before = version(f);
    const auto size = std::get<0>(before);
    sha256 hash;
    hash.start();
    vec<u8> block(128 * 1024);
    for (u64 offset = 0; offset < size;) {
        const auto length = std::min<u64>(block.size(), size - offset);
        auto n = f.read(offset, {{reinterpret_cast<io::byte *>(block.data()), length}}).value();
        if (!n)
            return false;
        hash.update(block.data(), n);
        offset += n;
    }
    const auto digest = hash.finish();
    if (str_view(reinterpret_cast<const char *>(digest.data()), digest.size()) != expected)
        return false;
    // A replacement can leave the original handle unchanged.
    return before == version(f) && before == version(open_file(root, name, access::inspect));
}

path root_path(const path &input) {
    auto absolute = std::filesystem::absolute(input);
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

u32 windows_mode(DWORD attributes) {
    if (attributes & FILE_ATTRIBUTE_DIRECTORY)
        return 0040777;
    return attributes & FILE_ATTRIBUTE_READONLY ? 0100444 : 0100666;
}
}

struct directory_cursor::state {
    export_fs::directory handle;
    bool filter_root;
    vec<directory_entry> pending;
    usize offset{};

    state(const export_fs::directory &directory, bool filter) : filter_root(filter) {
        handle = directory.reopen().value();
    }
};

directory_cursor::directory_cursor(const export_fs::directory &directory, bool filter_root)
    : impl(std::make_unique<state>(directory, filter_root)) {}
directory_cursor::~directory_cursor() = default;
directory_cursor::directory_cursor(directory_cursor &&) noexcept = default;
directory_cursor &directory_cursor::operator=(directory_cursor &&) noexcept = default;

vec<directory_entry> directory_cursor::next(usize max_bytes, bool &eof) {
    vec<directory_entry> entries;
    usize bytes{};
    eof = false;
    while (bytes < max_bytes || entries.empty()) {
        while (impl->offset < impl->pending.size() && (bytes < max_bytes || entries.empty())) {
            auto &entry = impl->pending[impl->offset++];
            bytes += entry.name.size() + 32;
            entries.push_back(std::move(entry));
        }
        if (!entries.empty()) {
            if (impl->offset == impl->pending.size()) {
                impl->pending.clear();
                impl->offset = 0;
            }
            return entries;
        }
        impl->pending.clear();
        impl->offset = 0;
        try {
            auto batch = wil::GetFileInfo<FileFullDirectoryInfo>(impl->handle.native_handle().h);
            if (!batch) {
                eof = true;
                break;
            }
            for (const auto &item : wil::create_next_entry_offset_iterator(batch.get())) {
                wstr_view name(item.FileName, item.FileNameLength / sizeof(wchar_t));
                if (name == L"." || name == L".." || (impl->filter_root && hidden_root_name(name)) ||
                    (item.FileAttributes & FILE_ATTRIBUTE_REPARSE_POINT))
                    continue;
                auto bytes = export_fs::path(name).u8string();
                auto seconds = [](LARGE_INTEGER time) {
                    return u32(time.QuadPart / 10000000 - 11644473600LL);
                };
                impl->pending.push_back({str(reinterpret_cast<const char *>(bytes.data()), bytes.size()),
                                         u64(item.EndOfFile.QuadPart), windows_mode(item.FileAttributes),
                                         seconds(item.LastAccessTime), seconds(item.LastWriteTime)});
            }
        } catch (const wil::ResultException &error) {
            throw_system_error(error);
        }
    }
    return entries;
}

u32 file_mode(const export_fs::io::handle &file, const export_fs::io::stat_t &) {
    try {
        return windows_mode(wil::GetFileInfo<FileBasicInfo>(file.native_handle().h).FileAttributes);
    } catch (const wil::ResultException &error) {
        throw_system_error(error);
    }
}

void apply_attributes(export_fs::file &file, bool writable_handle, u32 flags, u32 options,
                      u32 mode, u32 atime, u32 mtime, u64 size) {
    export_fs::file attributes;
    if (!writable_handle) {
        attributes = file.reopen(export_fs::file::mode::attr_write).value();
    }
    const HANDLE handle = writable_handle ? file.native_handle().h : attributes.native_handle().h;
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
        file.truncate(size).value();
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
    return std::filesystem::canonical(home.get());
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
    auto root = export_fs::io::directory_handle::directory({}, export_fs::root_path(path)).value();
    auto name = wire_path(export_fs::io::to_win32_path(root, export_fs::io::win32_path_namespace::dos).value());
    return {std::move(root), "windows", std::move(name)};
}

arr<u64, 11> volume_info(const export_fs::io::handle &file, bool read_only) {
    using want = export_fs::io::statfs_t::want;
    export_fs::io::statfs_t info(file, want::bsize | want::blocks | want::bfree | want::bavail);
    return {info.f_bsize, info.f_bsize, info.f_blocks, std::min(info.f_bfree, info.f_blocks),
            info.f_bavail, 0, 0, 0, 0, u64(read_only ? 1 : 0), 255};
}
opt<str> read_link(const export_fs::io::path_handle &, const export_fs::path &) { return {}; }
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
    explicit subscription(const directory &dir) {
        handle.reset(open_child(dir, ".", access::watch, creation::open_existing).h);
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

    void replace(directory dir, str name, str_view remove) {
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
void directory_watches::replace(directory dir, str name, str_view remove) {
    impl->replace(std::move(dir), std::move(name), remove);
}
} // namespace ssho::export_fs
