#define WINFSP_DLL_INTERNAL
#include <winfsp/winfsp.h>
#include <winternl.h>
#include <cstdint>
#include <cstring>
#include <cwchar>
#include <memory>
#include <new>
#include <map>
#include <mutex>
#include <shared_mutex>
#include <string>

#define API extern "C" __declspec(dllexport)

namespace {
using FS = FSP_FILE_SYSTEM;
using Info = FSP_FSCTL_FILE_INFO;
using Volume = FSP_FSCTL_VOLUME_INFO;

// Synchronous ABI shared with internal/mnt/sftp/dispatch_windows.go. All pointers
// in a request are borrowed for the duration of one callback.
enum class Op : UINT32 {
    Volume, Stat, Open, Create, Close, Read, Write, Flush, GetInfo,
    SetBasic, SetSize, CanDelete, Remove, Rename, List,
};

struct Metadata {
    UINT64 size, modified;
    UINT32 attributes;
};

struct Request {
    Op op;
    UINT32 options, access, attributes;
    PVOID handle;
    PWSTR name;
    PVOID buffer;
    UINT64 offset, writeTime;
    UINT32 length, transferred;
    Metadata info;
};
static_assert(sizeof(Request) == 88);
using Callback = NTSTATUS (*)(ULONG_PTR, Request *);

struct Node {
    std::wstring name;
    UINT64 index, generation = 0;
    size_t refs = 0;
    std::mutex update;
};

struct File {
    std::shared_ptr<Node> node;
    std::shared_mutex io;
    UINT64 generation = 0;
    File *next, **link;
    PVOID directory;
    ~File() { FspFileSystemDeleteDirectoryBuffer(&directory); }
};

struct Mount {
    ULONG_PTR id;
    Callback callback;
    FS *fs = nullptr;
    std::unique_ptr<BYTE[]> security;
    // Rename and deletion exclude path users. The registry lock never spans SFTP.
    std::shared_mutex names;
    std::mutex registry;
    std::map<std::wstring, std::shared_ptr<Node>> nodes;
    UINT64 nextIndex = 0;
    File *files = nullptr;

    void attach(File *file, PCWSTR name, Info *info)
    {
        std::lock_guard guard(registry);
        auto &node = nodes[name];
        if (!node) {
            node = std::make_shared<Node>();
            node->name = name;
            node->index = ++nextIndex;
        }
        ++node->refs;
        file->node = node;
        file->generation = node->generation;
        info->IndexNumber = node->index;
        file->link = &files;
        file->next = files;
        if (files)
            files->link = &file->next;
        files = file;
    }

    void detach(Node &node)
    {
        nodes.erase(node.name);
        node.name.clear();
    }

    // The old destination stays alive through its open files, without a path.
    void rename(Node &node, const std::wstring &target)
    {
        if (node.name == target)
            return;
        if (auto old = nodes.find(target); old != nodes.end())
            detach(*old->second);
        auto source = node.name;
        auto move = [&](auto it) {
            auto item = nodes.extract(it);
            item.key().replace(0, source.size(), target);
            item.mapped()->name = item.key();
            ++item.mapped()->generation;
            nodes.insert(std::move(item));
        };
        move(nodes.find(source));
        auto prefix = source + L"\\";
        auto it = nodes.lower_bound(prefix);
        while (it != nodes.end() && it->first.starts_with(prefix))
            move(it++);
    }

    void close(File *file)
    {
        std::shared_lock path(names);
        {
            std::lock_guard guard(registry);
            *file->link = file->next;
            if (file->next)
                file->next->link = file->link;
            auto &node = *file->node;
            if (!--node.refs && !node.name.empty())
                nodes.erase(node.name);
        }
        {
            std::unique_lock guard(file->io);
            Request r{.op = Op::Close, .handle = file};
            callback(id, &r);
        }
        delete file;
    }

    ~Mount()
    {
        if (!fs)
            return;
        FspFileSystemStopDispatcher(fs);
        // Forced unmount may leave files without a final Close notification.
        while (files)
            close(files);
        FspFileSystemDelete(fs);
    }
};

Mount &owner(FS *fs) { return *static_cast<Mount *>(fs->UserContext); }

void describe(const Metadata &m, Info &info)
{
    info = {};
    info.FileAttributes = m.attributes;
    info.FileSize = m.size;
    info.AllocationSize = (m.size + 4095) & ~UINT64(4095);
    info.CreationTime = info.LastAccessTime = info.LastWriteTime = info.ChangeTime = m.modified;
}

NTSTATUS call(FS *fs, Request &r, Info *info = nullptr)
{
    auto &m = owner(fs);
    if (!r.handle) {
        std::shared_lock path(m.names);
        return m.callback(m.id, &r);
    }
    auto &file = *static_cast<File *>(r.handle);
    auto &node = *file.node;
    if (r.op == Op::Rename || r.op == Op::Remove) {
        std::unique_lock path(m.names);
        if (node.name.empty())
            return r.op == Op::Remove ? STATUS_SUCCESS : STATUS_OBJECT_NAME_NOT_FOUND;
        r.buffer = node.name.data();
        auto status = m.callback(m.id, &r);
        if (NT_SUCCESS(status)) {
            if (r.op == Op::Rename)
                m.rename(node, r.name);
            else
                m.detach(node);
        }
        return status;
    }
    std::shared_lock path(m.names);
    if (r.op == Op::Read) {
        std::shared_lock guard(file.io);
        return m.callback(m.id, &r);
    }
    std::unique_lock guard(file.io);
    if (r.op == Op::List || r.op == Op::CanDelete) {
        r.name = node.name.data();
        return m.callback(m.id, &r);
    }
    // Only send paths when a handle needs to refresh its SFTP cache key.
    if (r.op == Op::SetBasic || file.generation != node.generation)
        r.name = node.name.data();
    std::lock_guard update(node.update);
    auto status = m.callback(m.id, &r);
    if (NT_SUCCESS(status) && info) {
        file.generation = node.generation;
        describe(r.info, *info);
        info->IndexNumber = node.index;
    }
    return status;
}

NTSTATUS volume(FS *fs, Volume *info)
{
    *info = {};
    struct {
        UINT64 total, free;
        WCHAR label[32];
    } reply{};
    Request r{.op = Op::Volume, .buffer = &reply};
    auto status = call(fs, r);
    info->TotalSize = reply.total;
    info->FreeSize = reply.free;
    static_assert(sizeof info->VolumeLabel == sizeof reply.label);
    info->VolumeLabelLength = static_cast<UINT16>(r.transferred * sizeof(WCHAR));
    std::memcpy(info->VolumeLabel, reply.label, sizeof reply.label);
    return status;
}

NTSTATUS security(FS *fs, PVOID, PSECURITY_DESCRIPTOR out, SIZE_T *size)
{
    if (!size)
        return STATUS_SUCCESS;
    auto sd = owner(fs).security.get();
    DWORD length = GetSecurityDescriptorLength(sd);
    SIZE_T capacity = *size;
    *size = length;
    if (length > capacity)
        return STATUS_BUFFER_OVERFLOW;
    if (out)
        std::memcpy(out, sd, length);
    return STATUS_SUCCESS;
}

NTSTATUS lookup(FS *fs, PWSTR name, PUINT32 attributes, PSECURITY_DESCRIPTOR out, SIZE_T *size)
{
    Request r{.op = Op::Stat, .name = name};
    auto status = call(fs, r);
    if (!NT_SUCCESS(status))
        return status;
    if (attributes)
        *attributes = r.info.attributes;
    return security(fs, nullptr, out, size);
}

NTSTATUS openFile(FS *fs, Op op, PWSTR name, UINT32 options, UINT32 access,
                  UINT32 attrs, PVOID *context, Info *info)
{
    constexpr UINT32 unsupported = FILE_CREATE_TREE_CONNECTION | FILE_NO_EA_KNOWLEDGE |
        FILE_OPEN_BY_FILE_ID | FILE_RESERVE_OPFILTER | FILE_OPEN_REQUIRING_OPLOCK |
        FILE_COMPLETE_IF_OPLOCKED | FILE_WRITE_THROUGH;
    if ((options & unsupported) ||
        ((options & FILE_DIRECTORY_FILE) && (options & FILE_NON_DIRECTORY_FILE)))
        return STATUS_INVALID_PARAMETER;

    auto file = new (std::nothrow) File{};
    if (!file)
        return STATUS_INSUFFICIENT_RESOURCES;
    Request r{op, options, access, attrs, file, name};
    auto &m = owner(fs);
    std::shared_lock path(m.names);
    auto status = m.callback(m.id, &r);
    if (!NT_SUCCESS(status)) {
        delete file;
        return status;
    }
    describe(r.info, *info);
    m.attach(file, name, info);
    *context = file;
    return STATUS_SUCCESS;
}

NTSTATUS resize(FS *fs, PVOID h, UINT64 size, BOOLEAN allocation, Info *info)
{
    Request r{.op = Op::SetSize, .options = allocation, .handle = h, .offset = size};
    return call(fs, r, info);
}

NTSTATUS list(FS *fs, PVOID h, PWSTR, PWSTR marker, PVOID data, ULONG length, PULONG bytes)
{
    *bytes = 0;
    auto dir = &static_cast<File *>(h)->directory;
    NTSTATUS status = STATUS_SUCCESS;
    if (FspFileSystemAcquireDirectoryBuffer(dir, marker == nullptr, &status)) {
        Request r{.op = Op::List, .handle = h, .buffer = dir};
        status = call(fs, r);
        FspFileSystemReleaseDirectoryBuffer(dir);
    }
    if (NT_SUCCESS(status))
        FspFileSystemReadDirectoryBuffer(dir, marker, data, length, bytes);
    return status;
}

const FSP_FILE_SYSTEM_INTERFACE operations = [] {
    FSP_FILE_SYSTEM_INTERFACE ops{};
    ops.GetVolumeInfo = volume;
    ops.SetVolumeLabel = [](FS *fs, PWSTR, Volume *info) { return volume(fs, info); };
    ops.GetSecurityByName = lookup;
    ops.GetSecurity = security;
    ops.Open = [](FS *fs, PWSTR name, UINT32 opts, UINT32 access, PVOID *h, Info *info) {
        return openFile(fs, Op::Open, name, opts, access, 0, h, info);
    };
    ops.Create = [](FS *fs, PWSTR name, UINT32 opts, UINT32 access, UINT32 attrs,
                    PSECURITY_DESCRIPTOR, UINT64, PVOID *h, Info *info) {
        return openFile(fs, Op::Create, name, opts, access, attrs, h, info);
    };
    ops.Close = [](FS *fs, PVOID h) { owner(fs).close(static_cast<File *>(h)); };
    ops.Overwrite = [](FS *fs, PVOID h, UINT32, BOOLEAN, UINT64, Info *info) {
        return resize(fs, h, 0, FALSE, info);
    };
    ops.SetFileSize = resize;
    ops.GetFileInfo = [](FS *fs, PVOID h, Info *info) {
        Request r{.op = Op::GetInfo, .handle = h};
        return call(fs, r, info);
    };
    ops.SetBasicInfo = [](FS *fs, PVOID h, UINT32 attrs, UINT64, UINT64 access,
                          UINT64 write, UINT64, Info *info) {
        Request r{.op = Op::SetBasic, .attributes = attrs, .handle = h,
                  .offset = access, .writeTime = write};
        return call(fs, r, info);
    };
    ops.Read = [](FS *fs, PVOID h, PVOID buf, UINT64 off, ULONG len, PULONG bytes) {
        Request r{.op = Op::Read, .handle = h, .buffer = buf, .offset = off, .length = len};
        auto status = call(fs, r);
        *bytes = r.transferred;
        return status;
    };
    ops.Write = [](FS *fs, PVOID h, PVOID buf, UINT64 off, ULONG len, BOOLEAN append,
                   BOOLEAN constrained, PULONG bytes, Info *info) {
        Request r{.op = Op::Write, .options = UINT32(append | constrained << 1),
                  .handle = h, .buffer = buf, .offset = off, .length = len};
        auto status = call(fs, r, info);
        *bytes = r.transferred;
        return status;
    };
    ops.Flush = [](FS *fs, PVOID h, Info *info) -> NTSTATUS {
        if (!h)
            return STATUS_SUCCESS;
        Request r{.op = Op::Flush, .handle = h};
        return call(fs, r, info);
    };
    ops.CanDelete = [](FS *fs, PVOID h, PWSTR) {
        Request r{.op = Op::CanDelete, .handle = h};
        return call(fs, r);
    };
    ops.Cleanup = [](FS *fs, PVOID h, PWSTR, ULONG flags) {
        if (flags & FspCleanupDelete) {
            Request r{.op = Op::Remove, .handle = h};
            call(fs, r);
        }
    };
    ops.Rename = [](FS *fs, PVOID h, PWSTR, PWSTR target, BOOLEAN replace) {
        Request r{.op = Op::Rename, .options = replace, .handle = h, .name = target};
        return call(fs, r);
    };
    ops.ReadDirectory = list;
    return ops;
}();
} // namespace

struct DirectoryEntry {
    Metadata info;
    UINT32 offset, length;
};
static_assert(sizeof(DirectoryEntry) == 32);

API NTSTATUS SshoFspAddEntries(PVOID *dir, const DirectoryEntry *items, size_t count,
                              PCWSTR names, size_t units)
{
    alignas(FSP_FSCTL_DIR_INFO) BYTE storage[sizeof(FSP_FSCTL_DIR_INFO) + 255 * sizeof(WCHAR)]{};
    auto entry = reinterpret_cast<FSP_FSCTL_DIR_INFO *>(storage);
    for (size_t i = 0; i < count; ++i) {
        const auto &item = items[i];
        if (item.length > 255)
            return STATUS_NAME_TOO_LONG;
        if (item.offset > units || item.length > units - item.offset)
            return STATUS_INVALID_PARAMETER;
        auto bytes = item.length * sizeof(WCHAR);
        entry->Size = static_cast<UINT16>(sizeof *entry + bytes);
        describe(item.info, entry->FileInfo);
        std::memcpy(entry->FileNameBuf, names + item.offset, bytes);
        NTSTATUS status = STATUS_SUCCESS;
        if (!FspFileSystemFillDirectoryBuffer(dir, entry, &status))
            return status;
    }
    return STATUS_SUCCESS;
}

extern "C" BOOL SshoSelectDriver(void);

API BOOL SshoFspCheck(size_t requestSize)
{
    UINT32 version = 0;
    static const BOOL driver = SshoSelectDriver();
    return requestSize == sizeof(Request) && NT_SUCCESS(FspVersion(&version)) &&
           version == 0x00020002 && driver;
}

API NTSTATUS SshoFspMount(PWSTR path, BOOL readOnly, PSECURITY_DESCRIPTOR sd,
                          ULONG_PTR id, Callback callback, Mount **result)
{
    *result = nullptr;
    if (!path || !*path || !id || !callback || !sd)
        return STATUS_INVALID_PARAMETER;
    std::unique_ptr<Mount> mount(new (std::nothrow) Mount{id, callback});
    if (!mount)
        return STATUS_INSUFFICIENT_RESOURCES;
    DWORD length = GetSecurityDescriptorLength(sd);
    mount->security.reset(new (std::nothrow) BYTE[length]);
    if (!mount->security)
        return STATUS_INSUFFICIENT_RESOURCES;
    std::memcpy(mount->security.get(), sd, length);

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
    NTSTATUS status = FspFileSystemCreate(device, &params, &operations, &mount->fs);
    if (!NT_SUCCESS(status))
        return status;
    mount->fs->UserContext = mount.get();
    status = FspFileSystemSetMountPoint(mount->fs, path);
    if (!NT_SUCCESS(status))
        return status;
    status = FspFileSystemStartDispatcher(mount->fs, 0);
    if (!NT_SUCCESS(status))
        return status;
    if (std::wcscmp(path, L"*:") == 0)
        path[0] = FspFileSystemMountPoint(mount->fs)[0];
    *result = mount.release();
    return STATUS_SUCCESS;
}

API void SshoFspUnmount(Mount *mount)
{
    delete mount;
}
