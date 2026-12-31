#pragma once

#include <windows.h>
#include <winternl.h>
#include <system_error>

extern "C" NTSYSAPI NTSTATUS NTAPI NtQueryInformationFile(
    HANDLE, PIO_STATUS_BLOCK, PVOID, ULONG, FILE_INFORMATION_CLASS);

namespace ssho::windows {

// FileModeInformation reports the mode of the inherited file object.
// A pipe name alone says nothing about either endpoint's I/O mode.
inline bool overlapped(HANDLE handle) {
    IO_STATUS_BLOCK status{};
    ULONG mode{};
    const auto result = NtQueryInformationFile(handle, &status, &mode, sizeof(mode),
                                               static_cast<FILE_INFORMATION_CLASS>(16));
    if (result < 0)
        throw std::system_error(RtlNtStatusToDosError(result), std::system_category(), "FileModeInformation");
    return !(mode & (FILE_SYNCHRONOUS_IO_ALERT | FILE_SYNCHRONOUS_IO_NONALERT));
}

} // namespace ssho::windows
