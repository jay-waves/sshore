#include "winfsp_bridge.hpp"
#include <format>
#include <wil/resource.h>
#include <cstdint>
#include <cstring>
#include <cwchar>
#include <filesystem>
#include <map>
#include <memory>
#include <mutex>
#include <new>
#include <shared_mutex>
#include <stdexcept>
#include <string>
#include <system_error>

namespace ssho::winfsp {
using fs = FSP_FILE_SYSTEM;
using fs_path = std::filesystem::path;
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
    context &client;
    fs *fs = nullptr;
    PSECURITY_DESCRIPTOR security;
    // Rename and deletion exclude path users. The registry lock never spans RPC.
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
            dispatch(client, r);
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
        return dispatch(m.client, r);
    }
    auto &file = *static_cast<struct file *>(r.handle);
    auto &node = *file.node;
    if (r.op == op::Rename || r.op == op::Remove) {
        std::unique_lock path(m.names);
        if (node.name.empty())
            return r.op == op::Remove ? STATUS_SUCCESS : STATUS_OBJECT_NAME_NOT_FOUND;
        r.buffer = node.name.data();
        auto status = dispatch(m.client, r);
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
        return dispatch(m.client, r);
    }
    std::unique_lock guard(file.io);
    if (r.op == op::List || r.op == op::CanDelete) {
        r.name = node.name.data();
        return dispatch(m.client, r);
    }
    if (node.name.empty() && r.op == op::SetBasic)
        r.name = node.name.data(); // A detached directory no longer has a safe SETSTAT path.
    // Only send paths when a handle needs to refresh its RPC cache key.
    if (!node.name.empty() && file.generation != node.generation)
        r.name = node.name.data();
    std::lock_guard update(node.update);
    auto status = dispatch(m.client, r);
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
    auto sd = owner(fs).security;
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
    auto status = dispatch(m.client, r);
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

PVOID *client_slot(PVOID handle) {
    return &static_cast<file *>(handle)->client;
}

NTSTATUS add_entry(PVOID *dir, const metadata &attributes, std::wstring_view name) {
    if (name.size() > 255)
        return STATUS_NAME_TOO_LONG;
    alignas(FSP_FSCTL_DIR_INFO) BYTE storage[sizeof(FSP_FSCTL_DIR_INFO) + 255 * sizeof(WCHAR)]{};
    auto entry = reinterpret_cast<FSP_FSCTL_DIR_INFO *>(storage);
    const auto bytes = name.size() * sizeof(WCHAR);
    entry->Size = static_cast<UINT16>(sizeof *entry + bytes);
    describe(attributes, entry->FileInfo);
    std::memcpy(entry->FileNameBuf, name.data(), bytes);
    NTSTATUS status = STATUS_SUCCESS;
    FspFileSystemFillDirectoryBuffer(dir, entry, &status);
    return status;
}

// WinFsp's side-by-side DLL selects its driver by installation directory.
// A registered installation alone does not mean its driver is running.
static fs_path active_runtime() {
    wchar_t directory[MAX_PATH];
    DWORD size = sizeof directory;
    if (RegGetValueW(HKEY_LOCAL_MACHINE, L"SOFTWARE\\WinFsp", L"SxsDir",
                     RRF_SUBKEY_WOW6432KEY | RRF_RT_REG_SZ, nullptr, directory, &size) != ERROR_SUCCESS)
        return {};
    fs_path root(directory);
    if (!root.is_absolute())
        return {};
    if (!root.has_filename())
        root = root.parent_path();
    auto name = root.filename().wstring();
    if (!name.starts_with(L"sxs."))
        return {};
    wil::unique_schandle scm(OpenSCManagerW(nullptr, nullptr, SC_MANAGER_CONNECT));
    if (!scm)
        return {};
    auto service_name = L"WinFsp+" + name.substr(4);
    wil::unique_schandle service(OpenServiceW(scm.get(), service_name.c_str(), SERVICE_QUERY_STATUS));
    SERVICE_STATUS state{};
    if (!service || !QueryServiceStatus(service.get(), &state) || state.dwCurrentState != SERVICE_RUNNING)
        return {};
    return root / L"bin" / L"winfsp-x64.dll";
}

static wil::unique_hmodule load_runtime() {
    auto path = active_runtime();
    wil::unique_hmodule module(path.empty()
        ? LoadLibraryExW(L"winfsp-x64.dll", nullptr, LOAD_LIBRARY_SEARCH_APPLICATION_DIR | LOAD_LIBRARY_SEARCH_SYSTEM32)
        : LoadLibraryExW(path.c_str(), nullptr, LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR | LOAD_LIBRARY_SEARCH_SYSTEM32));
    if (!module)
        throw std::system_error(GetLastError(), std::system_category(), "Load WinFsp runtime");
    return module;
}

mount_ptr start(context &client, PWSTR path, bool read_only, PSECURITY_DESCRIPTOR sd) {
    static const auto runtime = load_runtime();
    UINT32 version{};
    if (!NT_SUCCESS(FspVersion(&version)) || version != 0x00020002)
        throw std::runtime_error("Expected WinFsp 2.2");
    if (!path || !*path || !sd)
        throw std::invalid_argument("Invalid WinFsp mount parameters");

    // The client owns the descriptor until after the dispatcher stops.
    mount_ptr instance(new mount{client, nullptr, sd}, unmount);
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
    params.ReadOnlyVolume = read_only;
    wcscpy_s(params.FileSystemName, L"ssho");

    WCHAR device[] = L"" FSP_FSCTL_DISK_DEVICE_NAME;
    auto check = [](NTSTATUS status) {
        if (!NT_SUCCESS(status))
            throw std::runtime_error(std::format("WinFsp mount failed (NTSTATUS {})", status));
    };
    check(FspFileSystemCreate(device, &params, &operations, &instance->fs));
    instance->fs->UserContext = instance.get();
    check(FspFileSystemSetMountPoint(instance->fs, path));
    check(FspFileSystemStartDispatcher(instance->fs, 0));
    return instance;
}

void unmount(mount *instance) noexcept {
    delete instance;
}
} // namespace ssho::winfsp
