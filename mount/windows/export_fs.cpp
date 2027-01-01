#include "export_fs.hpp"
#include "export_platform.hpp"
#include <algorithm>
#include <cstring>
#include <format>
#include <memory>
#include <windows.h>
#include <winternl.h>

extern "C" NTSYSAPI NTSTATUS NTAPI NtSetInformationFile(
    HANDLE, PIO_STATUS_BLOCK, PVOID, ULONG, FILE_INFORMATION_CLASS);
extern "C" NTSYSAPI NTSTATUS NTAPI NtQueryVolumeInformationFile(
    HANDLE, PIO_STATUS_BLOCK, PVOID, ULONG, ULONG);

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

expected<usize> file::read(u64 offset, std::span<char> buffer) const noexcept {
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

void file::write(u64 offset, str_view data) const {
    const bool append = mode() == access::append;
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

void file::resize(u64 length) const {
    FILE_END_OF_FILE_INFO info{};
    info.EndOfFile.QuadPart = length;
    if (!SetFileInformationByHandle(get(), FileEndOfFileInfo, &info, sizeof info)) fail();
}

void file::setattr(const attribute_update &change) const {
    owner reopened;
    if (!writable() && mode() != access::attributes) {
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
        resize(*change.size);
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

void file::sync() const {
    if (!FlushFileBuffers(get())) fail();
}

void file::close() {
    if (!CloseHandle(resource.release())) fail();
}

owner open_child(const dir &root, const std::filesystem::path &input, access mode, creation create, bool writable_on_create) {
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
    case access::append:
    case access::write:
        rights |= FILE_GENERIC_WRITE;
        [[fallthrough]];
    case access::read:
        rights |= FILE_GENERIC_READ;
        flags |= FILE_NON_DIRECTORY_FILE;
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
    }
    ULONG disposition = create == creation::only_if_not_exist ? FILE_CREATE :
                        create == creation::if_needed ? FILE_OPEN_IF : FILE_OPEN;
    HANDLE h{};
    IO_STATUS_BLOCK status{};
    const auto attrs = writable_on_create ? FILE_ATTRIBUTE_NORMAL : FILE_ATTRIBUTE_READONLY;
    auto rc = NtCreateFile(&h, rights, &obj, &status, nullptr, attrs,
                           FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE,
                           disposition, flags, nullptr, 0);
    if (rc < 0)
        throw std::system_error(RtlNtStatusToDosError(rc), std::system_category());
    return owner(h);
}
} // namespace ssho::fio

namespace ssho::export_server {
arr<u64, 11> volume_info(const fio::fd &file, bool read_only) {
    // FileFsFullSizeInformation (7) keeps the query relative to the pinned handle.
    struct {
        LARGE_INTEGER total, available, free;
        ULONG sectors, bytes;
    } info{};
    IO_STATUS_BLOCK status{};
    auto rc = NtQueryVolumeInformationFile(file.get(), &status, &info, sizeof info, 7);
    if (rc < 0) throw std::system_error(RtlNtStatusToDosError(rc), std::system_category());
    auto unit = u64(info.sectors) * info.bytes;
    auto total = u64(info.total.QuadPart);
    return {unit, unit, total, std::min(total, u64(info.free.QuadPart)),
            u64(info.available.QuadPart), 0, 0, 0, 0, u64(read_only), 255};
}
} // namespace ssho::export_server

namespace ssho::export_fs {
void mkdir(const fio::dir &root, const path &name) {
    fio::open_dir(root, name, fio::creation::only_if_not_exist);
}

void remove(const fio::dir &root, const path &name, bool is_dir) {
    auto f = fio::open_file(root, name, is_dir ? fio::access::remove_dir : fio::access::remove);
    FILE_DISPOSITION_INFO info{TRUE};
    if (!SetFileInformationByHandle(f.get(), FileDispositionInfo, &info, sizeof info))
        throw std::system_error(GetLastError(), std::system_category());
}

void rename(const fio::dir &root, const path &from, const path &to, bool replace) {
    auto dest = parent(root, to);
    // Only the final entry may be a reparse point. Keep both parents pinned.
    auto src = parent(root, from);
    auto f = fio::open_file(src, from.filename(), fio::access::rename);
    const auto leaf = to.filename();
    if (leaf.native().size() > USHRT_MAX / sizeof(wchar_t))
        throw std::system_error(errors::filename_too_long);
    const auto bytes = static_cast<DWORD>(leaf.native().size() * sizeof(wchar_t));
    const auto size = static_cast<ULONG>(sizeof(FILE_RENAME_INFO) + bytes);
    auto buffer = std::make_unique<octet[]>(size);
    auto *info = reinterpret_cast<FILE_RENAME_INFO *>(buffer.get());
    info->Flags = replace ? FILE_RENAME_FLAG_REPLACE_IF_EXISTS | FILE_RENAME_FLAG_POSIX_SEMANTICS : 0;
    info->RootDirectory = dest.get();
    info->FileNameLength = bytes;
    std::memcpy(info->FileName, leaf.c_str(), bytes);
    // winternl.h omits FileRenameInformationEx. Class 10 ignores POSIX semantics.
    constexpr auto rename_ex = static_cast<FILE_INFORMATION_CLASS>(65);
    IO_STATUS_BLOCK status{};
    auto rc = NtSetInformationFile(f.get(), &status, info, size, rename_ex);
    if (rc < 0)
        throw std::system_error(RtlNtStatusToDosError(rc), std::system_category());
}
} // namespace ssho::export_fs
