#include <winsock2.h>
#include "winfsp_bridge.hpp"
#include <sddl.h>
#include "mount_client.hpp"
#include "mirror.hpp"
#include <algorithm>
#include <condition_variable>
#include <fcntl.h>
#include <iostream>
#include <list>
#include <memory>
#include <mutex>
#include <stdexcept>
#include <string_view>
#include <thread>

namespace ssho {
namespace winfsp {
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
    if (rc == -ENOTEMPTY)
        return STATUS_DIRECTORY_NOT_EMPTY;
    if (rc == -EEXIST)
        return STATUS_OBJECT_NAME_COLLISION;
    if (rc == -EOPNOTSUPP)
        return STATUS_NOT_SUPPORTED;
    if (rc == -EROFS)
        return STATUS_MEDIA_WRITE_PROTECTED;
    return rc ? STATUS_IO_DEVICE_ERROR : STATUS_SUCCESS;
}

struct remote_file {
    mount_client &owner;
    file_id id{};
    explicit remote_file(mount_client &remote) : owner(remote) {}
    ~remote_file() { if (id) owner.close(id); }
};

// The pool owns one reference. Expiry and watch invalidation cannot rebind
// a WinFsp file that still owns its own reference.
class metadata_pool {
    using lease = arc<remote_file>;
    struct item {
        str path;
        lease file;
        steady_clock::time_point expires;
    };
    mount_client &remote;
    std::mutex mutex;
    std::condition_variable_any changed;
    std::list<item> entries;
    u64 epoch{};
    std::jthread timer;

    void expire(std::stop_token stop) {
        std::unique_lock lock(mutex);
        while (!stop.stop_requested()) {
            if (entries.empty()) {
                changed.wait(lock, stop, [&] { return !entries.empty(); });
                continue;
            }
            auto next = entries.front().expires;
            if (next > steady_clock::now()) {
                changed.wait_until(lock, stop, next, [] { return false; });
                continue;
            }
            auto file = std::move(entries.front().file);
            entries.pop_front();
            lock.unlock();
            file.reset();
            lock.lock();
        }
    }

  public:
    explicit metadata_pool(mount_client &owner) : remote(owner) {}

    int acquire(const str &path, lease &out) {
        std::lock_guard lock(mutex);
        const auto current = remote.metadata_epoch();
        if (epoch != current) {
            entries.clear();
            epoch = current;
        }
        const auto now = steady_clock::now();
        while (!entries.empty() && entries.front().expires <= now)
            entries.pop_front();
        if (auto it = std::ranges::find(entries, path, &item::path); it != entries.end()) {
            out = it->file;
            return 0;
        }
        auto file = std::make_shared<remote_file>(remote);
        if (int rc = remote.open(path, file->id, O_RDONLY, 0, mount_client::intent::metadata))
            return rc;
        out = std::move(file);
        if (entries.size() < 64) {
            if (!timer.joinable())
                timer = std::jthread([this](std::stop_token stop) { expire(stop); });
            entries.push_back({path, out, now + std::chrono::seconds(5)});
            changed.notify_one();
        }
        return 0;
    }
};

struct context {
    mount_client &remote;
    const volume_mirror &mirror;
    metadata_pool pool{remote};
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
        file_id handle{};
        arc<remote_file> metadata;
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
        constexpr auto query = FILE_READ_ATTRIBUTES | FILE_READ_EA | READ_CONTROL | SYNCHRONIZE;
        if (!remote.read_write() && !info.directory && !info.symlink &&
            (r.access & FILE_READ_ATTRIBUTES) && !(r.access & ~query)) {
            if (int rc = pool.acquire(file->path, file->metadata))
                return status(rc);
            file->handle = file->metadata->id;
            if (int rc = remote.fstat(file->handle, info))
                return status(rc);
        } else if (!info.directory && (create || write || (remote.read_write() &&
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
        if (r.op == op::SetSize) {
            if (file.append_only)
                return STATUS_ACCESS_DENIED;
            attribute_update change{};
            change.size = r.offset;
            change.shrink_only = r.options != 0;
            if (int rc = remote.setattr(nullptr, file.handle, change, &info))
                return status(rc);
            r.info = describe(info, true);
            return STATUS_SUCCESS;
        }
        if (r.options && !file.append_only) {
            if (int rc = remote.fstat(file.handle, info))
                return status(rc);
        }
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
        auto slot = r.handle ? client_slot(r.handle) : nullptr;
        auto file = slot ? static_cast<opened *>(*slot) : nullptr;
        if (r.op == op::volume) {
            filesystem_space stats{};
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
            return status(remote.check_empty(mirror.resolve(path_of(r.name), true).path));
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
            auto convert = [](UINT64 ticks, opt<u32> &out) {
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
            attrs info{};
            if (int rc = remote.setattr(file->path.c_str(), file->handle, change, &info))
                return status(rc);
            r.info = describe(info, true);
            return STATUS_SUCCESS;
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
            box<opened> owned(file);
            *slot = nullptr;
            if (owned->handle && !owned->metadata)
                remote.close(owned->handle);
            return STATUS_SUCCESS;
        }
        if (r.op == op::read) {
            if (file->metadata)
                return STATUS_ACCESS_DENIED;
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
            auto location = mirror.resolve(path_of(r.name));
            directory_snapshot items;
            if (!location.child.empty())
                items = std::make_shared<const listing>(listing{{location.child, ancestor}});
            else {
                auto result = remote.list(location.path);
                if (!result)
                    return status(result.error());
                items = std::move(*result);
            }
            auto dir = static_cast<PVOID *>(r.buffer);
            wchar_t buffer[255];
            for (const auto &item : *items) {
                int n;
                if (mirror.drives && location.path == "/" && item.name.size() == 2 &&
                    item.name[1] == ':' && volume_mirror::letter(item.name[0])) {
                    buffer[0] = wchar_t(item.name[0] | 32);
                    n = 1;
                } else {
                    n = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, item.name.data(),
                                            int(item.name.size()), buffer, 255);
                }
                std::wstring_view name(buffer, n);
                if (!valid_component(name))
                    continue;
                auto rc = add_entry(dir, describe(item.info, remote.read_write()), name);
                if (!NT_SUCCESS(rc))
                    return rc;
            }
            return STATUS_SUCCESS;
        }
        return STATUS_NOT_SUPPORTED;
    }
};

NTSTATUS dispatch(context &client, request &r) noexcept {
    try {
        return client.serve(r);
    } catch (mirror_error e) {
        if (e == mirror_error::missing)
            return STATUS_OBJECT_NAME_NOT_FOUND;
        return e == mirror_error::denied ? STATUS_ACCESS_DENIED : STATUS_OBJECT_NAME_INVALID;
    } catch (...) {
        return STATUS_IO_DEVICE_ERROR;
    }
}
} // namespace winfsp

int serve_mount(mount_client &remote, str point, mount_lifetime &lifetime) {
    alignas(TOKEN_USER) BYTE buffer[sizeof(TOKEN_USER) + SECURITY_MAX_SID_SIZE];
    DWORD length;
    box<wchar_t, decltype(&LocalFree)> sid(nullptr, LocalFree);
    if (!GetTokenInformation(GetCurrentProcessToken(), TokenUser, buffer, sizeof buffer, &length) ||
        !ConvertSidToStringSidW(reinterpret_cast<TOKEN_USER *>(buffer)->User.Sid, std::out_ptr(sid)))
        throw std::runtime_error("Cannot resolve account SID");
    std::wstring sddl = std::wstring(L"O:") + sid.get() + L"G:" + sid.get() + L"D:P(A;;FA;;;" + sid.get() + L")(A;;FA;;;SY)";
    box<void, decltype(&LocalFree)> sd(nullptr, LocalFree);
    if (!ConvertStringSecurityDescriptorToSecurityDescriptorW(sddl.c_str(), SDDL_REVISION_1, std::out_ptr(sd), nullptr))
        throw std::runtime_error("Cannot create mount security descriptor");
    volume_mirror mirror{lifetime.scopes ? "/" : remote.remote_root(), lifetime.mirror,
                         !lifetime.scopes && remote.uses_windows_paths()};
    if (point.empty()) {
        const DWORD drives = GetLogicalDrives();
        if (!drives)
            throw std::runtime_error("Cannot enumerate drive letters");
        for (char drive = 'Z'; drive >= 'D'; --drive) {
            if (!(drives & (1u << (drive - 'A')))) {
                point = str{drive, ':'};
                break;
            }
        }
        if (point.empty())
            throw std::runtime_error("No free drive letter");
        lifetime.destination = point + "\\";
        for (const auto &part : mirror.parts) {
            if (lifetime.destination.back() != '\\')
                lifetime.destination += '\\';
            lifetime.destination += part;
        }
    }
    remote.start_prefetch();
    winfsp::context state{remote, mirror};
    auto path = volume_mirror::utf16(point);
    auto mount = winfsp::start(state, path.data(), !remote.read_write(), sd.get());
    lifetime.announce(remote);
    if (lifetime.managed)
        lifetime.wait(remote);
    else
        std::cin.get();
    return 0;
}
} // namespace ssho
