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
fio::metadata mkdir(const fio::path_handle &root, const path &name, u32) {
    return fio::open_dir(root, name, fio::creation::only_if_not_exist).stat();
}

void remove(const fio::path_handle &root, const path &name, bool is_dir) {
    auto f = fio::open_file(root, name, is_dir ? fio::access::remove_dir : fio::access::remove);
    FILE_DISPOSITION_INFO info{TRUE};
    if (!SetFileInformationByHandle(f.get(), FileDispositionInfo, &info, sizeof info))
        throw std::system_error(GetLastError(), std::system_category());
}

void rename(const fio::path_handle &root, const path &from, const fio::path_handle &target, const path &to, bool replace) {
    auto dest = parent(target, to);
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
