#pragma once

#include "types.hpp"
#include <llfio/llfio.hpp>
#include <filesystem>
#ifdef _WIN32
#include <cstring>
#include <memory>
#include <windows.h>
#include <winternl.h>

extern "C" NTSYSAPI NTSTATUS NTAPI NtSetInformationFile(
    HANDLE, PIO_STATUS_BLOCK, PVOID, ULONG, FILE_INFORMATION_CLASS);
#else
#include <fcntl.h>
#include <linux/openat2.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <unistd.h>
#endif

namespace ssho::export_fs {
namespace io = LLFIO_V2_NAMESPACE;
using path = std::filesystem::path;
using base = io::path_handle;
using file = io::file_handle;
using directory = io::directory_handle;
using native = io::native_handle_type;
using bits = native::disposition;
using creation = file::creation;

enum class access { inspect, inspect_link, enumerate, read, write, attributes, resize, remove, remove_dir, rename };

// Keep the OS-specific resolution policy at the point of open. The returned
// LLFIO handle owns the object used by subsequent metadata and data operations.
#ifdef _WIN32
inline native open_child(const base &root, path name, access mode, creation create, bool writable_on_create = true) {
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
    return native(kind | (mode == access::enumerate ? bits::directory : bits::file | bits::seekable), h);
}
#else
inline native open_child(const base &root, const path &name, access mode, creation create, bool = true) {
    open_how how{};
    how.resolve = RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS;
    how.flags = O_CLOEXEC | O_NONBLOCK | O_NOCTTY;
    if (mode == access::inspect_link)
        how.flags = O_CLOEXEC | O_PATH | O_NOFOLLOW;
    else if (mode == access::inspect)
        how.flags = O_CLOEXEC | O_PATH;
    else if (mode == access::enumerate)
        how.flags |= O_DIRECTORY;
    else if (mode == access::write || mode == access::resize)
        how.flags |= O_RDWR;
    if (create == creation::only_if_not_exist || create == creation::if_needed) {
        how.flags |= O_CREAT;
        how.mode = 0600;
        if (create == creation::only_if_not_exist)
            how.flags |= O_EXCL;
    }
    int fd = static_cast<int>(syscall(SYS_openat2, root.native_handle().fd, name.c_str(), &how, sizeof how));
    if (fd < 0)
        throw std::system_error(errno, std::generic_category());
    auto kind = bits::kernel_handle | bits::readable;
    if (mode == access::write || mode == access::resize)
        kind |= bits::writable;
    return native(kind | (mode == access::enumerate ? bits::directory : bits::file | bits::seekable), fd);
}
#endif

inline directory open_dir(const base &root, const path &name, creation create = creation::open_existing) {
    return directory(open_child(root, name, access::enumerate, create), directory::flag::none);
}

inline file open_file(const base &root, const path &name, access mode,
                      creation create = creation::open_existing, bool writable_on_create = true) {
    file f(open_child(root, name, mode, create, writable_on_create), file::flag::none);
    if (mode == access::read || mode == access::write || mode == access::resize) {
        if (io::stat_t(f, io::stat_t::want::type).st_type != std::filesystem::file_type::regular)
            throw std::system_error(std::make_error_code(std::errc::operation_not_supported));
    }
    return f;
}

inline auto parent(const base &root, const path &name) {
    return open_dir(root, name.has_parent_path() ? name.parent_path() : ".");
}

inline void mkdir(const base &root, const path &name) {
#ifdef _WIN32
    open_dir(root, name, creation::only_if_not_exist);
#else
    auto dir = parent(root, name);
    if (mkdirat(dir.native_handle().fd, name.filename().c_str(), 0700))
        throw std::system_error(errno, std::generic_category());
#endif
}

inline void remove(const base &root, const path &name, bool is_dir) {
#ifdef _WIN32
    auto f = open_file(root, name, is_dir ? access::remove_dir : access::remove);
    FILE_DISPOSITION_INFO info{TRUE};
    if (!SetFileInformationByHandle(f.native_handle().h, FileDispositionInfo, &info, sizeof info))
        throw std::system_error(GetLastError(), std::system_category());
#else
    auto dir = parent(root, name);
    if (unlinkat(dir.native_handle().fd, name.filename().c_str(), is_dir ? AT_REMOVEDIR : 0))
        throw std::system_error(errno, std::generic_category());
#endif
}

inline void rename(const base &root, const path &from, const path &to, bool replace) {
    auto dest = parent(root, to);
#ifdef _WIN32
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
#else
    auto src = parent(root, from);
    if (renameat2(src.native_handle().fd, from.filename().c_str(), dest.native_handle().fd,
                  to.filename().c_str(), replace ? 0 : RENAME_NOREPLACE))
        throw std::system_error(errno, std::generic_category());
#endif
}
bool match_sha256(const base &, const path &, str_view expected);
} // namespace ssho::export_fs
