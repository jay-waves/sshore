#define NOMINMAX
#include <winsock2.h>
#include <winfsp/winfsp.h>
#include <winternl.h>
#include <sddl.h>
#include "mount_abi_windows.hpp"
#include "mount_sftp.hpp"
#include <algorithm>
#include <fcntl.h>
#include <iostream>
#include <memory>
#include <mutex>
#include <stdexcept>
#include <string_view>

extern "C" {
__declspec(dllimport) PVOID *ssho_fsp_client_slot(PVOID);
__declspec(dllimport) BOOL ssho_fsp_check(size_t);
__declspec(dllimport) NTSTATUS ssho_fsp_mount(PWSTR, BOOL, PSECURITY_DESCRIPTOR, ULONG_PTR,
                                             callback, void **);
__declspec(dllimport) void ssho_fsp_unmount(void *);
__declspec(dllimport) NTSTATUS ssho_fsp_add_entries(PVOID *, const directory_entry *, size_t,
                                                   PCWSTR, size_t);
}

namespace ssho {
namespace {
str path_of(PCWSTR name) {
    int n = WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, name, -1, nullptr, 0, nullptr, nullptr);
    if (!n)
        throw std::invalid_argument("Invalid file name");
    str path(n, 0);
    WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, name, -1, path.data(), n, nullptr, nullptr);
    path.pop_back();
    std::replace(path.begin(), path.end(), '\\', '/');
    if (!path.starts_with('/') || (path + "/").find("/../") != str::npos)
        throw std::invalid_argument("Invalid path");
    return path;
}

metadata describe(const attrs &a, bool writable) {
    bool dir = a.directory;
    return {dir ? 0 : a.filesize, (a.mtime + 11644473600ULL) * 10000000ULL,
            DWORD(dir ? FILE_ATTRIBUTE_DIRECTORY :
                  writable && (a.permissions & 0222) ? FILE_ATTRIBUTE_NORMAL : FILE_ATTRIBUTE_READONLY),
            a.atime};
}

NTSTATUS status(int rc) {
    if (rc == -ENOENT)
        return STATUS_OBJECT_NAME_NOT_FOUND;
    if (rc == -EACCES)
        return STATUS_ACCESS_DENIED;
    if (rc == -EEXIST)
        return STATUS_OBJECT_NAME_COLLISION;
    if (rc == -EOPNOTSUPP)
        return STATUS_NOT_SUPPORTED;
    if (rc == -EROFS)
        return STATUS_MEDIA_WRITE_PROTECTED;
    return rc ? STATUS_IO_DEVICE_ERROR : STATUS_SUCCESS;
}

struct context {
    sftp_mount &remote;
    const volume_mirror &mirror;
    static constexpr attrs ancestor{0, 0, true};

    int lookup(const volume_path &location, attrs &info) {
        if (location.child.empty())
            return remote.stat(location.path, info);
        info = ancestor;
        return 0;
    }
    struct opened {
        str path;
        std::mutex init;
        sftp_file handle{};
        bool directory{}, writable{}, append_only{}, synthetic{};
    };

    NTSTATUS open(request &r, PVOID *slot) {
        auto file = std::make_unique<opened>();
        const bool create = r.op == op::Create;
        auto location = mirror.resolve(path_of(r.name), create);
        file->synthetic = !location.child.empty();
        const bool dir = r.options & FILE_DIRECTORY_FILE;
        const auto write = r.access & (FILE_WRITE_DATA | FILE_APPEND_DATA);
        if (file->synthetic && write && !dir)
            return STATUS_ACCESS_DENIED;
        if (!remote.read_write() && (create || (write && !dir)))
            return STATUS_MEDIA_WRITE_PROTECTED;
        attrs info{};
        if (create && dir) {
            if (int rc = remote.mkdir(location.path.c_str(), 0777))
                return status(rc);
        }
        if (!create || dir) {
            if (int rc = lookup(location, info))
                return status(rc);
            if (info.directory && (r.options & FILE_NON_DIRECTORY_FILE))
                return STATUS_FILE_IS_A_DIRECTORY;
            if (!info.directory && dir)
                return STATUS_NOT_A_DIRECTORY;
        }
        file->path = std::move(location.path);
        file->directory = info.directory;
        file->writable = write && !info.directory;
        file->append_only = write == FILE_APPEND_DATA;
        // Bind data handles at open so a rename cannot redirect the first read.
        if (!info.directory && (create || write || (remote.read_write() &&
            (r.access & (FILE_READ_DATA | FILE_WRITE_ATTRIBUTES))))) {
            int flags = write ? (r.access & FILE_READ_DATA ? O_RDWR : O_WRONLY) : O_RDONLY;
            if (file->append_only)
                flags |= O_APPEND;
            if (create)
                flags |= O_CREAT | O_EXCL;
            if (int rc = remote.open(file->path, file->handle, flags, 0666))
                return status(rc);
            if (create) {
                if (int rc = remote.fstat(file->handle, info)) {
                    remote.close(file->handle);
                    return status(rc);
                }
            }
        }
        r.info = describe(info, remote.read_write());
        *slot = file.release();
        return STATUS_SUCCESS;
    }

    NTSTATUS update(request &r, opened &file) {
        if (!file.writable || !file.handle)
            return STATUS_ACCESS_DENIED;
        attrs info{};
        if (r.options && !file.append_only) {
            if (int rc = remote.fstat(file.handle, info))
                return status(rc);
        }
        if (r.op == op::SetSize) {
            if (file.append_only)
                return STATUS_ACCESS_DENIED;
            if (!r.options || r.offset < info.filesize) {
                if (int rc = remote.truncate(nullptr, r.offset, file.handle))
                    return status(rc);
            }
        } else {
            if (file.append_only && r.options != 1)
                return STATUS_ACCESS_DENIED;
            if (r.options & 1)
                r.offset = info.filesize;
            if (r.options & 2) {
                if (r.offset >= info.filesize) {
                    r.info = describe(info, true);
                    return STATUS_SUCCESS;
                }
                r.length = UINT32(std::min<UINT64>(r.length, info.filesize - r.offset));
            }
            int n = remote.write(file.handle, r.offset, static_cast<const char *>(r.buffer), r.length);
            if (n < 0)
                return status(n);
            r.transferred = n;
        }
        return refresh(r, file);
    }

    NTSTATUS refresh(request &r, opened &file) {
        attrs info{};
        if (file.synthetic) {
            r.info = describe(ancestor, false);
            return STATUS_SUCCESS;
        }
        int rc = file.handle ? remote.fstat(file.handle, info) : remote.stat(file.path, info);
        if (!rc)
            r.info = describe(info, remote.read_write());
        return status(rc);
    }

    NTSTATUS serve(request &r) {
        auto slot = r.handle ? ssho_fsp_client_slot(r.handle) : nullptr;
        auto file = slot ? static_cast<opened *>(*slot) : nullptr;
        if (r.op == op::volume) {
            sftp_statvfs_struct stats{};
            int rc = remote.space(stats);
            if (rc == -EOPNOTSUPP)
                return STATUS_SUCCESS;
            if (rc)
                return status(rc);
            auto &v = *static_cast<volume_reply *>(r.buffer);
            v.total = stats.f_blocks * stats.f_frsize;
            v.free = stats.f_bavail * stats.f_frsize;
            return STATUS_SUCCESS;
        }
        if (r.op == op::Stat) {
            attrs info{};
            if (int rc = lookup(mirror.resolve(path_of(r.name)), info))
                return status(rc);
            r.info = describe(info, remote.read_write());
            return STATUS_SUCCESS;
        }
        if (r.op == op::Open || r.op == op::Create)
            return open(r, slot);
        if (r.op == op::Rename || r.op == op::Remove) {
            if (!remote.read_write())
                return STATUS_MEDIA_WRITE_PROTECTED;
            auto path = mirror.resolve(path_of(static_cast<PCWSTR>(r.buffer)), true).path;
            if (r.op == op::Remove)
                return status(remote.remove(path.c_str(), file->directory));
            return status(remote.rename(path.c_str(), mirror.resolve(path_of(r.name), true).path.c_str(), r.options != 0));
        }
        if (r.op == op::CanDelete) {
            if (!remote.read_write())
                return STATUS_MEDIA_WRITE_PROTECTED;
            if (!file->directory)
                return STATUS_SUCCESS;
            listing children;
            if (int rc = remote.list(mirror.resolve(path_of(r.name), true).path, children))
                return status(rc);
            return children.empty() ? STATUS_SUCCESS : STATUS_DIRECTORY_NOT_EMPTY;
        }
        if (r.op == op::SetBasic && r.name && !*r.name) {
            if (!file->handle)
                return STATUS_FILE_DELETED;
            r.name = nullptr;
        }
        if (r.name && r.op != op::List)
            file->path = mirror.resolve(path_of(r.name)).path;
        if (r.op == op::SetBasic) {
            if (!remote.read_write())
                return STATUS_MEDIA_WRITE_PROTECTED;
            if (file->synthetic || (!file->directory && !file->handle))
                return STATUS_ACCESS_DENIED;
            attribute_update change{};
            if (!file->directory && r.attributes != INVALID_FILE_ATTRIBUTES)
                change.read_only = (r.attributes & FILE_ATTRIBUTE_READONLY) != 0;
            auto convert = [](UINT64 ticks, std::optional<u32> &out) {
                if (!ticks)
                    return true;
                const auto seconds = ticks / 10000000ULL - 11644473600ULL;
                if (seconds > UINT32_MAX)
                    return false;
                out = u32(seconds);
                return true;
            };
            if (!convert(r.offset, change.atime) || !convert(r.writeTime, change.mtime))
                return STATUS_INVALID_PARAMETER;
            if (int rc = remote.setattr(file->path.c_str(), file->handle, change))
                return status(rc);
            return refresh(r, *file);
        }
        if (r.op == op::write || r.op == op::SetSize)
            return update(r, *file);
        if (r.op == op::GetInfo || r.op == op::Flush) {
            if (r.op == op::Flush && file->writable) {
                if (int rc = remote.sync(file->handle))
                    return status(rc);
            }
            return refresh(r, *file);
        }
        if (r.op == op::Close) {
            // The bridge takes file.io exclusively for Close, including forced unmount.
            std::unique_ptr<opened> owned(file);
            *slot = nullptr;
            if (owned->handle)
                remote.close(owned->handle);
            return STATUS_SUCCESS;
        }
        if (r.op == op::read) {
            if (file->directory)
                return STATUS_FILE_IS_A_DIRECTORY;
            {
                std::lock_guard guard(file->init);
                if (!file->handle) {
                    if (int rc = remote.open(file->path, file->handle))
                        return status(rc);
                }
            }
            int n = remote.read(file->handle, r.offset, static_cast<char *>(r.buffer), r.length);
            if (n < 0)
                return status(n);
            r.transferred = n;
            return !n && r.length ? STATUS_END_OF_FILE : STATUS_SUCCESS;
        }
        if (r.op == op::List) {
            listing items;
            auto location = mirror.resolve(path_of(r.name));
            if (!location.child.empty())
                items.push_back({location.child, ancestor});
            else if (int rc = remote.list(location.path, items))
                return status(rc);
            auto dir = static_cast<PVOID *>(r.buffer);
            // Match the WinFsp bridge's component limit. Conversion fails on overflow.
            wchar_t buffer[255];
            for (auto &item : items) {
                if (mirror.drives && location.path == "/" && item.name.size() == 2 &&
                    item.name[1] == ':' && volume_mirror::letter(item.name[0]))
                    item.name.assign(1, char(item.name[0] | 32));
                int n = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, item.name.data(),
                                            int(item.name.size()), buffer, 255);
                std::wstring_view name(buffer, n);
                if (!valid_component(name))
                    continue;
                directory_entry d{describe(item.info, remote.read_write()), 0, UINT32(name.size())};
                auto rc = ssho_fsp_add_entries(dir, &d, 1, name.data(), name.size());
                if (!NT_SUCCESS(rc))
                    return rc;
            }
            return STATUS_SUCCESS;
        }
        return STATUS_NOT_SUPPORTED;
    }
};

NTSTATUS dispatch(ULONG_PTR id, request *r) noexcept {
    try {
        return reinterpret_cast<context *>(id)->serve(*r);
    } catch (mirror_error e) {
        if (e == mirror_error::missing)
            return STATUS_OBJECT_NAME_NOT_FOUND;
        return e == mirror_error::denied ? STATUS_ACCESS_DENIED : STATUS_OBJECT_NAME_INVALID;
    } catch (...) {
        return STATUS_IO_DEVICE_ERROR;
    }
}
} // namespace

int serve_mount(sftp_mount &remote, str point) {
    if (!ssho_fsp_check(sizeof(request)))
        throw std::runtime_error("WinFsp driver unavailable");
    alignas(TOKEN_USER) BYTE buffer[sizeof(TOKEN_USER) + SECURITY_MAX_SID_SIZE];
    DWORD length;
    PWSTR sid;
    if (!GetTokenInformation(GetCurrentProcessToken(), TokenUser, buffer, sizeof buffer, &length) ||
        !ConvertSidToStringSidW(reinterpret_cast<TOKEN_USER *>(buffer)->User.Sid, &sid))
        throw std::runtime_error("Cannot resolve account SID");
    std::wstring sddl = std::wstring(L"O:") + sid + L"G:" + sid + L"D:P(A;;FA;;;" + sid + L")(A;;FA;;;SY)";
    LocalFree(sid);
    PSECURITY_DESCRIPTOR sd;
    if (!ConvertStringSecurityDescriptorToSecurityDescriptorW(sddl.c_str(), SDDL_REVISION_1, &sd, nullptr))
        throw std::runtime_error("Cannot create mount security descriptor");
    context state{remote, remote.mirror};
    auto path = volume_mirror::utf16(point);
    void *mount = nullptr;
    auto rc = ssho_fsp_mount(path.data(), !remote.read_write(), sd, reinterpret_cast<ULONG_PTR>(&state), dispatch, &mount);
    LocalFree(sd);
    if (!NT_SUCCESS(rc))
        throw std::runtime_error("WinFsp mount failed");
    std::cout << "ready" << std::endl;
    std::cin.get();
    ssho_fsp_unmount(mount);
    return 0;
}
} // namespace ssho
