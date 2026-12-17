#define WINFSP_DLL_INTERNAL
#include <cstdint>
#include <cstring>
#include <cwchar>
#include <map>
#include <memory>
#include <mutex>
#include <new>
#include <shared_mutex>
#include <string>
#include <winfsp/winfsp.h>
#include <winternl.h>

#include "mount_abi_windows.hpp"

#define API extern "C" __declspec(dllexport)

namespace {
using fs = FSP_FILE_SYSTEM;
using info = FSP_FSCTL_FILE_INFO;
using volume_info = FSP_FSCTL_VOLUME_INFO;

struct node {
    std::wstring name;
    UINT64 index, generation = 0;
    size_t refs = 0;
    std::mutex update;
};

struct file {
    std::shared_ptr<node> node;
    std::shared_mutex io;
    UINT64 generation = 0;
    file *next, **link;
    PVOID directory;
    PVOID client = nullptr;
    ~file() {
        FspFileSystemDeleteDirectoryBuffer(&directory);
    }
};

struct mount {
    ULONG_PTR id;
    callback callback;
    fs *fs = nullptr;
    std::unique_ptr<BYTE[]> security;
    // Rename and deletion exclude path users. The registry lock never spans SFTP.
    std::shared_mutex names;
    std::mutex registry;
    std::map<std::wstring, std::shared_ptr<node>> nodes;
    UINT64 nextIndex = 0;
    file *files = nullptr;

    void attach(file *file, PCWSTR name, info *info) {
        std::lock_guard guard(registry);
        auto &node = nodes[name];
        if (!node) {
            node = std::make_shared<struct node>();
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

    void detach(node &node) {
        nodes.erase(node.name);
        node.name.clear();
    }

    // The old destination stays alive through its open files, without a path.
    void rename(node &node, const std::wstring &target) {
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

    void close(file *file) {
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
            request r{.op = op::Close, .handle = file};
            callback(id, &r);
        }
        delete file;
    }

    ~mount() {
        if (!fs)
            return;
        FspFileSystemStopDispatcher(fs);
        // Forced unmount may leave files without a final Close notification.
        while (files)
            close(files);
        FspFileSystemDelete(fs);
    }
};

mount &owner(fs *fs) {
    return *static_cast<mount *>(fs->UserContext);
}

void describe(const metadata &m, info &info) {
    info = {};
    info.FileAttributes = m.attributes;
    info.FileSize = m.size;
    info.AllocationSize = (m.size + 4095) & ~UINT64(4095);
    info.CreationTime = info.LastWriteTime = info.ChangeTime = m.modified;
    info.LastAccessTime = (m.accessSeconds + 11644473600ULL) * 10000000ULL;
}

NTSTATUS call(fs *fs, request &r, info *info = nullptr) {
    auto &m = owner(fs);
    if (!r.handle) {
        std::shared_lock path(m.names);
        return m.callback(m.id, &r);
    }
    auto &file = *static_cast<struct file *>(r.handle);
    auto &node = *file.node;
    if (r.op == op::Rename || r.op == op::Remove) {
        std::unique_lock path(m.names);
        if (node.name.empty())
            return r.op == op::Remove ? STATUS_SUCCESS : STATUS_OBJECT_NAME_NOT_FOUND;
        r.buffer = node.name.data();
        auto status = m.callback(m.id, &r);
        if (NT_SUCCESS(status)) {
            if (r.op == op::Rename)
                m.rename(node, r.name);
            else
                m.detach(node);
        }
        return status;
    }
    std::shared_lock path(m.names);
    if (r.op == op::read) {
        std::shared_lock guard(file.io);
        return m.callback(m.id, &r);
    }
    std::unique_lock guard(file.io);
    if (r.op == op::List || r.op == op::CanDelete) {
        r.name = node.name.data();
        return m.callback(m.id, &r);
    }
    if (node.name.empty() && r.op == op::SetBasic)
        r.name = node.name.data(); // A detached directory no longer has a safe SETSTAT path.
    // Only send paths when a handle needs to refresh its SFTP cache key.
    if (!node.name.empty() && file.generation != node.generation)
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

NTSTATUS volume(fs *fs, volume_info *info) {
    *info = {};
    volume_reply reply{};
    request r{.op = op::volume, .buffer = &reply};
    auto status = call(fs, r);
    info->TotalSize = reply.total;
    info->FreeSize = reply.free;
    static_assert(sizeof info->VolumeLabel == sizeof reply.label);
    info->VolumeLabelLength = static_cast<UINT16>(r.transferred * sizeof(WCHAR));
    std::memcpy(info->VolumeLabel, reply.label, sizeof reply.label);
    return status;
}

NTSTATUS security(fs *fs, PVOID, PSECURITY_DESCRIPTOR out, SIZE_T *size) {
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

NTSTATUS lookup(fs *fs, PWSTR name, PUINT32 attributes, PSECURITY_DESCRIPTOR out, SIZE_T *size) {
    request r{.op = op::Stat, .name = name};
    auto status = call(fs, r);
    if (!NT_SUCCESS(status))
        return status;
    if (attributes)
        *attributes = r.info.attributes;
    return security(fs, nullptr, out, size);
}

NTSTATUS open_file(fs *fs, op op, PWSTR name, UINT32 options, UINT32 access, UINT32 attrs,
                   PVOID *context, info *info) {
    constexpr UINT32 unsupported = FILE_CREATE_TREE_CONNECTION | FILE_NO_EA_KNOWLEDGE |
                                   FILE_OPEN_BY_FILE_ID | FILE_RESERVE_OPFILTER |
                                   FILE_OPEN_REQUIRING_OPLOCK | FILE_COMPLETE_IF_OPLOCKED |
                                   FILE_WRITE_THROUGH;
    if ((options & unsupported) ||
        ((options & FILE_DIRECTORY_FILE) && (options & FILE_NON_DIRECTORY_FILE)))
        return STATUS_INVALID_PARAMETER;

    auto file = new (std::nothrow) struct file();
    if (!file)
        return STATUS_INSUFFICIENT_RESOURCES;
    request r{op, options, access, attrs, file, name};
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

NTSTATUS resize(fs *fs, PVOID h, UINT64 size, BOOLEAN allocation, info *info) {
    request r{.op = op::SetSize, .options = allocation, .handle = h, .offset = size};
    return call(fs, r, info);
}

NTSTATUS list(fs *fs, PVOID h, PWSTR, PWSTR marker, PVOID data, ULONG length, PULONG bytes) {
    *bytes = 0;
    auto dir = &static_cast<struct file *>(h)->directory;
    NTSTATUS status = STATUS_SUCCESS;
    if (FspFileSystemAcquireDirectoryBuffer(dir, marker == nullptr, &status)) {
        request r{.op = op::List, .handle = h, .buffer = dir};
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
    ops.SetVolumeLabel = [](fs *fs, PWSTR, volume_info *info) { return volume(fs, info); };
    ops.GetSecurityByName = lookup;
    ops.GetSecurity = security;
    ops.Open = [](fs *fs, PWSTR name, UINT32 opts, UINT32 access, PVOID *h, info *info) {
        return open_file(fs, op::Open, name, opts, access, 0, h, info);
    };
    ops.Create = [](fs *fs, PWSTR name, UINT32 opts, UINT32 access, UINT32 attrs,
                    PSECURITY_DESCRIPTOR, UINT64, PVOID *h, info *info) {
        return open_file(fs, op::Create, name, opts, access, attrs, h, info);
    };
    ops.Close = [](fs *fs, PVOID h) { owner(fs).close(static_cast<struct file *>(h)); };
    ops.Overwrite = [](fs *fs, PVOID h, UINT32, BOOLEAN, UINT64, info *info) {
        return resize(fs, h, 0, FALSE, info);
    };
    ops.SetFileSize = resize;
    ops.GetFileInfo = [](fs *fs, PVOID h, info *info) {
        request r{.op = op::GetInfo, .handle = h};
        return call(fs, r, info);
    };
    ops.SetBasicInfo = [](fs *fs, PVOID h, UINT32 attrs, UINT64, UINT64 access, UINT64 write,
                          UINT64, info *info) {
        request r{.op = op::SetBasic,
                  .attributes = attrs,
                  .handle = h,
                  .offset = access,
                  .writeTime = write};
        return call(fs, r, info);
    };
    ops.Read = [](fs *fs, PVOID h, PVOID buf, UINT64 off, ULONG len, PULONG bytes) {
        request r{.op = op::read, .handle = h, .buffer = buf, .offset = off, .length = len};
        auto status = call(fs, r);
        *bytes = r.transferred;
        return status;
    };
    ops.Write = [](fs *fs, PVOID h, PVOID buf, UINT64 off, ULONG len, BOOLEAN append,
                   BOOLEAN constrained, PULONG bytes, info *info) {
        request r{.op = op::write,
                  .options = UINT32(append | constrained << 1),
                  .handle = h,
                  .buffer = buf,
                  .offset = off,
                  .length = len};
        auto status = call(fs, r, info);
        *bytes = r.transferred;
        return status;
    };
    ops.Flush = [](fs *fs, PVOID h, info *info) -> NTSTATUS {
        if (!h)
            return STATUS_SUCCESS;
        request r{.op = op::Flush, .handle = h};
        return call(fs, r, info);
    };
    ops.CanDelete = [](fs *fs, PVOID h, PWSTR) {
        request r{.op = op::CanDelete, .handle = h};
        return call(fs, r);
    };
    ops.Cleanup = [](fs *fs, PVOID h, PWSTR, ULONG flags) {
        if (flags & FspCleanupDelete) {
            request r{.op = op::Remove, .handle = h};
            call(fs, r);
        }
    };
    ops.Rename = [](fs *fs, PVOID h, PWSTR, PWSTR target, BOOLEAN replace) {
        request r{.op = op::Rename, .options = replace, .handle = h, .name = target};
        return call(fs, r);
    };
    ops.ReadDirectory = list;
    return ops;
}();
} // namespace

// The native worker owns this slot from Open through Close. Go treats the handle as opaque.
API PVOID *ssho_fsp_client_slot(PVOID handle) {
    return &static_cast<file *>(handle)->client;
}

API NTSTATUS ssho_fsp_add_entries(PVOID *dir, const directory_entry *items, size_t count,
                                  PCWSTR names, size_t units) {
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

extern "C" BOOL ssho_select_driver(void);

API BOOL ssho_fsp_check(size_t requestSize) {
    UINT32 version = 0;
    static const BOOL driver = ssho_select_driver();
    return requestSize == sizeof(request) && NT_SUCCESS(FspVersion(&version)) &&
           version == 0x00020002 && driver;
}

API NTSTATUS ssho_fsp_mount(PWSTR path, BOOL readOnly, PSECURITY_DESCRIPTOR sd, ULONG_PTR id,
                            callback callback, mount **result) {
    *result = nullptr;
    if (!path || !*path || !id || !callback || !sd)
        return STATUS_INVALID_PARAMETER;
    std::unique_ptr<mount> instance(new (std::nothrow) mount{id, callback});
    if (!instance)
        return STATUS_INSUFFICIENT_RESOURCES;
    DWORD length = GetSecurityDescriptorLength(sd);
    instance->security.reset(new (std::nothrow) BYTE[length]);
    if (!instance->security)
        return STATUS_INSUFFICIENT_RESOURCES;
    std::memcpy(instance->security.get(), sd, length);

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
    NTSTATUS status = FspFileSystemCreate(device, &params, &operations, &instance->fs);
    if (!NT_SUCCESS(status))
        return status;
    instance->fs->UserContext = instance.get();
    status = FspFileSystemSetMountPoint(instance->fs, path);
    if (!NT_SUCCESS(status))
        return status;
    status = FspFileSystemStartDispatcher(instance->fs, 0);
    if (!NT_SUCCESS(status))
        return status;
    if (std::wcscmp(path, L"*:") == 0)
        path[0] = FspFileSystemMountPoint(instance->fs)[0];
    *result = instance.release();
    return STATUS_SUCCESS;
}

API void ssho_fsp_unmount(mount *mount) {
    delete mount;
}
