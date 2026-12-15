#define WINFSP_DLL_INTERNAL
#include <winfsp/winfsp.h>
#include <cwchar>
#include <memory>
#include <new>

// WinFsp retains the interface until deletion. Only the callback entry points
// and an integer registration ID cross into native storage.
struct Mount {
    FSP_FILE_SYSTEM_INTERFACE callbacks;
    FSP_FILE_SYSTEM *fs = nullptr;

    ~Mount()
    {
        if (fs) {
            FspFileSystemStopDispatcher(fs);
            FspFileSystemDelete(fs);
        }
    }
};

extern "C" __declspec(dllexport) NTSTATUS SshoFspMount(
    PWSTR path, BOOL readOnly, const FSP_FILE_SYSTEM_INTERFACE *callbacks,
    size_t callbackBytes, ULONG_PTR id, Mount **result)
{
    *result = nullptr;
    if (callbackBytes != sizeof(FSP_FILE_SYSTEM_INTERFACE))
        return STATUS_REVISION_MISMATCH;
    if (!path || !*path || !callbacks || !id)
        return STATUS_INVALID_PARAMETER;
    // Never fall back to a system WinFsp instance if the sidecar is missing.
    if (std::wcscmp(FspSxsIdent(), L"ssho") != 0)
        return STATUS_NO_SUCH_DEVICE;

    std::unique_ptr<Mount> mount(new (std::nothrow) Mount{*callbacks});
    if (!mount)
        return STATUS_INSUFFICIENT_RESOURCES;

    FSP_FSCTL_VOLUME_PARAMS params{};
    params.Version = sizeof params;
    params.SectorSize = 512;
    params.SectorsPerAllocationUnit = 1;
    FILETIME now;
    GetSystemTimeAsFileTime(&now);
    params.VolumeCreationTime = (UINT64(now.dwHighDateTime) << 32) | now.dwLowDateTime;
    params.CaseSensitiveSearch = 1;
    params.CasePreservedNames = 1;
    params.UnicodeOnDisk = 1;
    params.PersistentAcls = 1;
    params.FlushAndPurgeOnCleanup = 1;
    params.UmFileContextIsUserContext2 = 1;
    params.ReadOnlyVolume = readOnly != FALSE;
    wcscpy_s(params.FileSystemName, L"ssho");

    WCHAR device[] = L"" FSP_FSCTL_DISK_DEVICE_NAME;
    NTSTATUS status = FspFileSystemCreate(device, &params, &mount->callbacks, &mount->fs);
    if (!NT_SUCCESS(status))
        return status;
    mount->fs->UserContext = reinterpret_cast<PVOID>(id);
    status = FspFileSystemSetMountPoint(mount->fs, path);
    if (!NT_SUCCESS(status))
        return status;
    status = FspFileSystemStartDispatcher(mount->fs, 0);
    if (!NT_SUCCESS(status))
        return status;
    *result = mount.release();
    return STATUS_SUCCESS;
}

extern "C" __declspec(dllexport) void SshoFspUnmount(Mount *mount)
{
    delete mount;
}
