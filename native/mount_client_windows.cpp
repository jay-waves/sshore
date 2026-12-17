#define NOMINMAX
#include <winsock2.h>
#include <winfsp/winfsp.h>
#include <winternl.h>
#include <sddl.h>
#include "mount_abi_windows.hpp"
#include "mount_sftp.hpp"
#include <algorithm>
#include <iostream>
#include <map>
#include <stdexcept>

extern "C" {
__declspec(dllimport) BOOL ssho_fsp_check(size_t);
__declspec(dllimport) NTSTATUS ssho_fsp_mount(PWSTR, BOOL, PSECURITY_DESCRIPTOR, ULONG_PTR,
                                             callback, void **);
__declspec(dllimport) void ssho_fsp_unmount(void *);
__declspec(dllimport) NTSTATUS ssho_fsp_add_entries(PVOID *, const directory_entry *, size_t,
                                                   PCWSTR, size_t);
}

namespace ssho {
namespace {
std::wstring wide(const std::string &s) {
    int n = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, s.data(), int(s.size()), nullptr, 0);
    std::wstring result(n, 0);
    if (n)
        MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, s.data(), int(s.size()), result.data(), n);
    return result;
}

std::string path_of(PCWSTR name) {
    int n = WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, name, -1, nullptr, 0, nullptr, nullptr);
    if (!n)
        throw std::invalid_argument("Invalid file name");
    std::string path(n, 0);
    WideCharToMultiByte(CP_UTF8, WC_ERR_INVALID_CHARS, name, -1, path.data(), n, nullptr, nullptr);
    path.pop_back();
    std::replace(path.begin(), path.end(), '\\', '/');
    if (!path.starts_with('/') || (path + "/").find("/../") != std::string::npos)
        throw std::invalid_argument("Invalid path");
    return path;
}

metadata describe(const attrs &a) {
    bool dir = a.directory;
    return {dir ? 0 : a.filesize, (a.mtime + 11644473600ULL) * 10000000ULL,
            DWORD(dir ? FILE_ATTRIBUTE_DIRECTORY : FILE_ATTRIBUTE_READONLY)};
}

NTSTATUS status(int rc) {
    if (rc == -ENOENT)
        return STATUS_OBJECT_NAME_NOT_FOUND;
    if (rc == -EACCES)
        return STATUS_ACCESS_DENIED;
    return rc ? STATUS_IO_DEVICE_ERROR : STATUS_SUCCESS;
}

struct context {
    sftp_mount &remote;
    std::mutex lock;
    struct opened {
        std::string path;
        std::shared_ptr<sftp_file_struct> handle;
    };
    std::map<void *, opened> files;

    NTSTATUS serve(request &r) {
        std::unique_lock guard(lock);
        if (r.op == op::volume)
            return STATUS_SUCCESS;
        if (r.op == op::Stat || r.op == op::Open || r.op == op::GetInfo || r.op == op::Flush) {
            auto path = r.name ? path_of(r.name) : files.at(r.handle).path;
            guard.unlock();
            attrs info{};
            if (int rc = remote.stat(path, info))
                return status(rc);
            r.info = describe(info);
            if (r.op == op::Open) {
                bool dir = info.directory;
                if (dir && (r.options & FILE_NON_DIRECTORY_FILE))
                    return STATUS_FILE_IS_A_DIRECTORY;
                if (!dir && (r.options & FILE_DIRECTORY_FILE))
                    return STATUS_NOT_A_DIRECTORY;
                guard.lock();
                files.emplace(r.handle, opened{std::move(path), {}});
            }
            return STATUS_SUCCESS;
        }
        if (r.op == op::Close) {
            auto item = files.extract(r.handle);
            guard.unlock();
            return STATUS_SUCCESS;
        }
        if (r.op == op::read) {
            auto &file = files.at(r.handle);
            if (!file.handle) {
                sftp_file raw{};
                if (int rc = remote.open(file.path, raw))
                    return status(rc);
                file.handle.reset(raw, [this](sftp_file f) { remote.close(f); });
            }
            // A concurrent close may erase the map entry while this read is queued.
            auto handle = file.handle;
            guard.unlock();
            int n = remote.read(handle.get(), r.offset, static_cast<char *>(r.buffer), r.length);
            if (n < 0)
                return status(n);
            r.transferred = n;
            return !n && r.length ? STATUS_END_OF_FILE : STATUS_SUCCESS;
        }
        if (r.op == op::List) {
            guard.unlock();
            std::vector<entry> items;
            if (int rc = remote.list(path_of(r.name), items))
                return status(rc);
            auto dir = static_cast<PVOID *>(r.buffer);
            for (const auto &item : items) {
                auto name = wide(item.name);
                if (name.empty() || name.size() > 255 || name.find_first_of(L"\\:") != name.npos)
                    continue;
                directory_entry d{describe(item.info), 0, UINT32(name.size())};
                auto rc = ssho_fsp_add_entries(dir, &d, 1, name.data(), name.size());
                if (!NT_SUCCESS(rc))
                    return rc;
            }
            return STATUS_SUCCESS;
        }
        return STATUS_MEDIA_WRITE_PROTECTED;
    }
};

NTSTATUS dispatch(ULONG_PTR id, request *r) noexcept {
    try {
        return reinterpret_cast<context *>(id)->serve(*r);
    } catch (...) {
        return STATUS_IO_DEVICE_ERROR;
    }
}
} // namespace

int serve_mount(sftp_mount &remote, std::string point) {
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
    context state{remote};
    auto path = wide(point);
    void *mount = nullptr;
    auto rc = ssho_fsp_mount(path.data(), TRUE, sd, reinterpret_cast<ULONG_PTR>(&state), dispatch, &mount);
    LocalFree(sd);
    if (!NT_SUCCESS(rc))
        throw std::runtime_error("WinFsp mount failed");
    std::cout << "ready" << std::endl;
    std::cin.get();
    ssho_fsp_unmount(mount);
    return 0;
}
} // namespace ssho
