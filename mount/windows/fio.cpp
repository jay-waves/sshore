#include "fio.hpp"
#include <algorithm>
#include <cstring>
#include <format>
#include <memory>
#include <windows.h>
#include <winternl.h>

namespace ssho::fio {
void close_handle::operator()(void *handle) const noexcept { CloseHandle(handle); }

file_key file::identity() const noexcept {
    FILE_ID_INFO id{};
    if (!GetFileInformationByHandleEx(get(), FileIdInfo, &id, sizeof(id))) return {};
    file_key key{id.VolumeSerialNumber};
    std::memcpy(key.data() + 1, id.FileId.Identifier, sizeof(id.FileId.Identifier));
    return key;
}

read_claim::read_claim(file_key id, bool writing) : key(id) {
    if (key == file_key{}) return;
    auto name = std::format(L"Local\\ssho.file.{}.{}.{}", key[0], key[1], key[2]);
    owner event(CreateEventW(nullptr, TRUE, FALSE, name.c_str()));
    if (!event) return;
    if (GetLastError() == ERROR_ALREADY_EXISTS) {
        if (writing) SetEvent(event.get());
    } else {
        marker = std::move(event);
    }
}

bool read_claim::available() const noexcept {
    return marker && WaitForSingleObject(marker.get(), 0) == WAIT_TIMEOUT;
}

namespace {
[[noreturn]] void fail() { throw std::system_error(GetLastError(), std::system_category()); }

OVERLAPPED position(u64 offset) {
    OVERLAPPED pos{};
    pos.Offset = DWORD(offset);
    pos.OffsetHigh = DWORD(offset >> 32);
    return pos;
}
}

path_handle path_handle::clone() const {
    HANDLE copy{};
    if (!DuplicateHandle(GetCurrentProcess(), get(), GetCurrentProcess(), &copy, 0, FALSE, DUPLICATE_SAME_ACCESS))
        fail();
    return path_handle(owner(copy));
}

file reopen(const path_handle &node, access_mask mode) {
    if (mode & access::data) {
        auto type = node.stat().id.type;
        if (type == 0x80) throw std::system_error(std::make_error_code(std::errc::is_a_directory));
        if (type) throw std::system_error(errors::operation_not_supported);
    }
    DWORD rights = FILE_READ_ATTRIBUTES;
    if (mode & access::read) rights |= GENERIC_READ;
    if (mode & access::write) rights |= GENERIC_WRITE;
    if (mode == access::resize) rights |= FILE_WRITE_DATA | FILE_WRITE_ATTRIBUTES;
    if (mode == access::attributes) rights |= FILE_WRITE_ATTRIBUTES;
    auto h = ReOpenFile(node.get(), rights, FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE,
                        FILE_FLAG_BACKUP_SEMANTICS);
    if (h == INVALID_HANDLE_VALUE) fail();
    return file(owner(h), mode);
}

bool file::try_lock(lock_type type, u64 start, u64 length) const {
    auto range = position(start);
    if (!length) length = UINT64_MAX - start;
    if (type == lock_type::unlock) {
        if (!UnlockFileEx(get(), 0, DWORD(length), DWORD(length >> 32), &range)) fail();
        return true;
    }
    auto flags = LOCKFILE_FAIL_IMMEDIATELY | (type == lock_type::exclusive ? LOCKFILE_EXCLUSIVE_LOCK : 0);
    if (LockFileEx(get(), flags, 0, DWORD(length), DWORD(length >> 32), &range)) return true;
    if (GetLastError() == ERROR_LOCK_VIOLATION) return false;
    fail();
}

expected<usize> file::read_at(u64 offset, std::span<char> buffer) const noexcept {
    if (offset > INT64_MAX) return unexpected_error(std::errc::invalid_argument);
    auto pos = position(offset);
    DWORD n{};
    if (!ReadFile(get(), buffer.data(), DWORD(buffer.size()), &n, &pos)) {
        auto error = GetLastError();
        if (error == ERROR_HANDLE_EOF) return 0;
        return std::unexpected(error_code(error, std::system_category()));
    }
    return n;
}

void file::write_at(u64 offset, str_view data) const {
    const bool append = can(access::append);
    if (!append && (offset > INT64_MAX || data.size() > INT64_MAX - offset))
        throw std::system_error(errors::invalid_argument);
    while (!data.empty()) {
        // All-ones offsets request an atomic append, even across independent opens.
        auto pos = position(append ? UINT64_MAX : offset);
        DWORD n{};
        if (!WriteFile(get(), data.data(), DWORD(data.size()), &n, &pos)) fail();
        if (!n) throw std::system_error(errors::io_error);
        data.remove_prefix(n);
        offset += n;
    }
}

u64 file::size() const {
    LARGE_INTEGER length;
    if (!GetFileSizeEx(get(), &length)) fail();
    return u64(length.QuadPart);
}

void file::set_size(u64 length) const {
    FILE_END_OF_FILE_INFO info{};
    info.EndOfFile.QuadPart = length;
    if (!SetFileInformationByHandle(get(), FileEndOfFileInfo, &info, sizeof info)) fail();
}

void file::apply(const attribute_update &change) const {
    owner reopened;
    if (!writable() && !can(access::attributes)) {
        auto h = ReOpenFile(get(), FILE_READ_ATTRIBUTES | FILE_WRITE_ATTRIBUTES,
                            FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE, 0);
        if (h == INVALID_HANDLE_VALUE) fail();
        reopened.reset(h);
    }
    const HANDLE handle = reopened ? reopened.get() : get();
    FILE_BASIC_INFO info{};
    if (change.mode || change.read_only) {
        FILE_BASIC_INFO current{};
        if (!GetFileInformationByHandleEx(handle, FileBasicInfo, &current, sizeof current)) fail();
        if (!(current.FileAttributes & FILE_ATTRIBUTE_DIRECTORY)) {
            auto attrs = current.FileAttributes & ~(FILE_ATTRIBUTE_NORMAL | FILE_ATTRIBUTE_READONLY);
            if (change.read_only ? *change.read_only : !(*change.mode & 0222))
                attrs |= FILE_ATTRIBUTE_READONLY;
            info.FileAttributes = attrs ? attrs : FILE_ATTRIBUTE_NORMAL;
        }
    }
    if (change.size && (!change.shrink_only || *change.size < size())) {
        set_size(*change.size);
        // Windows can defer the automatic timestamp update until handle close.
        FILETIME now;
        GetSystemTimeAsFileTime(&now);
        info.LastWriteTime = {now.dwLowDateTime, static_cast<LONG>(now.dwHighDateTime)};
    }
    auto ticks = [](u32 seconds) { return (seconds + 11644473600LL) * 10000000; };
    if (change.atime) info.LastAccessTime.QuadPart = ticks(*change.atime);
    if (change.mtime) info.LastWriteTime.QuadPart = ticks(*change.mtime);
    if ((info.FileAttributes || info.LastWriteTime.QuadPart || info.LastAccessTime.QuadPart) &&
        !SetFileInformationByHandle(handle, FileBasicInfo, &info, sizeof info)) fail();
}

void file::flush() const {
    if (!FlushFileBuffers(get())) fail();
}

void file::close() {
    if (!CloseHandle(resource.release())) fail();
}

owner open_child(const path_handle &root, const std::filesystem::path &input, access_mask mode, creation create, bool writable_on_create) {
    wstr_view name = input.native();
    wstr normalized;
    if (name == L".") {
        name = name.substr(0, 0);
    } else if (name.contains(L'/')) {
        normalized.assign(name);
        std::ranges::replace(normalized, L'/', L'\\');
        name = normalized;
    }
    if (name.size() > USHRT_MAX / sizeof(wchar_t))
        throw std::system_error(errors::filename_too_long);
    auto size = static_cast<USHORT>(name.size() * sizeof(wchar_t));
    UNICODE_STRING relative{size, size, const_cast<wchar_t *>(name.data())};
    OBJECT_ATTRIBUTES obj{};
    InitializeObjectAttributes(&obj, &relative, OBJ_CASE_INSENSITIVE | OBJ_DONT_REPARSE,
                               root.get(), nullptr);
    ACCESS_MASK rights = SYNCHRONIZE | FILE_READ_ATTRIBUTES;
    ULONG flags = FILE_SYNCHRONOUS_IO_NONALERT;
    switch (mode) {
    case access::watch:
        flags = FILE_DIRECTORY_FILE; // Asynchronous ReadDirectoryChangesW.
        rights |= FILE_LIST_DIRECTORY;
        break;
    case access::enumerate:
        rights |= FILE_LIST_DIRECTORY | FILE_TRAVERSE;
        flags |= FILE_DIRECTORY_FILE;
        break;
    case access::resize:
        rights |= FILE_WRITE_DATA;
        flags |= FILE_NON_DIRECTORY_FILE;
        [[fallthrough]];
    case access::attributes: rights |= FILE_WRITE_ATTRIBUTES; break;
    case access::remove: flags |= FILE_NON_DIRECTORY_FILE; rights |= DELETE; break;
    case access::remove_dir: flags |= FILE_DIRECTORY_FILE; rights |= DELETE; break;
    case access::rename:
        rights |= DELETE;
        flags |= FILE_OPEN_REPARSE_POINT;
        break;
    case access::inspect_link:
    case access::inspect: break;
    default:
        if (mode & access::read) rights |= FILE_GENERIC_READ;
        if (mode & access::write) rights |= FILE_GENERIC_WRITE;
        flags |= FILE_NON_DIRECTORY_FILE;
        break;
    }
    ULONG disposition = create == creation::only_if_not_exist ? FILE_CREATE :
                        create == creation::if_needed ? FILE_OPEN_IF : FILE_OPEN;
    HANDLE h{};
    IO_STATUS_BLOCK status{};
    const auto attrs = writable_on_create ? FILE_ATTRIBUTE_NORMAL : FILE_ATTRIBUTE_READONLY;
    auto rc = NtCreateFile(&h, rights, &obj, &status, nullptr, attrs,
                           FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE,
                           disposition, flags, nullptr, 0);
    // RtlNtStatusToDosError collapses STATUS_FILE_IS_A_DIRECTORY into access denied.
    if (rc == static_cast<NTSTATUS>(0xC00000BA))
        throw std::system_error(std::make_error_code(std::errc::is_a_directory));
    if (rc < 0)
        throw std::system_error(RtlNtStatusToDosError(rc), std::system_category());
    return owner(h);
}
} // namespace ssho::fio
