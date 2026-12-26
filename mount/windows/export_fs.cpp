#include "export_fs.hpp"
#include <cstring>
#include <memory>
#include <windows.h>
#include <winternl.h>

extern "C" NTSYSAPI NTSTATUS NTAPI NtSetInformationFile(
    HANDLE, PIO_STATUS_BLOCK, PVOID, ULONG, FILE_INFORMATION_CLASS);

namespace ssho::export_fs {
native open_child(const base &root, const path &input, access mode, creation create, bool writable_on_create) {
    auto name = input;
    name.make_preferred();
    if (name == ".")
        name.clear();
    if (name.native().size() > USHRT_MAX / sizeof(wchar_t))
        throw std::system_error(std::make_error_code(std::errc::filename_too_long));
    auto size = static_cast<USHORT>(name.native().size() * sizeof(wchar_t));
    UNICODE_STRING relative{size, size, const_cast<wchar_t *>(name.c_str())};
    OBJECT_ATTRIBUTES obj{};
    InitializeObjectAttributes(&obj, &relative, OBJ_CASE_INSENSITIVE | OBJ_DONT_REPARSE,
                               root.native_handle().h, nullptr);
    ACCESS_MASK rights = SYNCHRONIZE | FILE_READ_ATTRIBUTES;
    ULONG flags = FILE_SYNCHRONOUS_IO_NONALERT;
    auto kind = bits::kernel_handle | bits::readable;
    switch (mode) {
    case access::watch:
        flags = FILE_DIRECTORY_FILE; // Asynchronous ReadDirectoryChangesW.
        rights |= FILE_LIST_DIRECTORY;
        break;
    case access::enumerate:
        rights |= FILE_LIST_DIRECTORY | FILE_TRAVERSE;
        flags |= FILE_DIRECTORY_FILE;
        break;
    case access::write:
        rights |= FILE_GENERIC_WRITE;
        kind |= bits::writable;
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
    return native(kind | ((mode == access::enumerate || mode == access::watch) ? bits::directory : bits::file | bits::seekable), h);
}

void mkdir(const base &root, const path &name) {
    open_dir(root, name, creation::only_if_not_exist);
}

void remove(const base &root, const path &name, bool is_dir) {
    auto f = open_file(root, name, is_dir ? access::remove_dir : access::remove);
    FILE_DISPOSITION_INFO info{TRUE};
    if (!SetFileInformationByHandle(f.native_handle().h, FileDispositionInfo, &info, sizeof info))
        throw std::system_error(GetLastError(), std::system_category());
}

void rename(const base &root, const path &from, const path &to, bool replace) {
    auto dest = parent(root, to);
    // Only the final entry may be a reparse point. Keep both parents pinned.
    auto src = parent(root, from);
    auto f = open_file(src, from.filename(), access::rename);
    const auto leaf = to.filename();
    if (leaf.native().size() > USHRT_MAX / sizeof(wchar_t))
        throw std::system_error(std::make_error_code(std::errc::filename_too_long));
    const auto bytes = static_cast<DWORD>(leaf.native().size() * sizeof(wchar_t));
    const auto size = static_cast<ULONG>(sizeof(FILE_RENAME_INFO) + bytes);
    auto buffer = std::make_unique<std::byte[]>(size);
    auto *info = reinterpret_cast<FILE_RENAME_INFO *>(buffer.get());
    info->Flags = replace ? FILE_RENAME_FLAG_REPLACE_IF_EXISTS | FILE_RENAME_FLAG_POSIX_SEMANTICS : 0;
    info->RootDirectory = dest.native_handle().h;
    info->FileNameLength = bytes;
    std::memcpy(info->FileName, leaf.c_str(), bytes);
    // winternl.h omits FileRenameInformationEx. Class 10 ignores POSIX semantics.
    constexpr auto rename_ex = static_cast<FILE_INFORMATION_CLASS>(65);
    IO_STATUS_BLOCK status{};
    auto rc = NtSetInformationFile(f.native_handle().h, &status, info, size, rename_ex);
    if (rc < 0)
        throw std::system_error(RtlNtStatusToDosError(rc), std::system_category());
}
} // namespace ssho::export_fs
