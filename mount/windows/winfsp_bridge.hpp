#pragma once

#include <winfsp/winfsp.h>
#include <memory>
#include <string_view>

namespace ssho::winfsp {
struct context;
struct mount;

// Borrowed by the synchronous WinFsp callback.
enum class op : UINT32 {
    volume,
    Stat,
    Open,
    Create,
    Close,
    read,
    write,
    Flush,
    GetInfo,
    SetBasic,
    SetSize,
    CanDelete,
    Remove,
    Rename,
    List,
};

struct metadata {
    UINT64 size, modified;
    UINT32 attributes, accessSeconds;
    UINT64 index;
};

struct request {
    op op;
    UINT32 options, access, attributes;
    PVOID handle;
    PWSTR name;
    PVOID buffer;
    UINT64 offset, writeTime;
    UINT32 length, transferred;
    metadata info;
};

struct volume_reply {
    UINT64 total, free;
    WCHAR label[32];
};

NTSTATUS dispatch(context &, request &) noexcept;
PVOID *client_slot(PVOID handle);
NTSTATUS add_entry(PVOID *directory, const metadata &info, std::wstring_view name);

void unmount(mount *) noexcept;
using mount_ptr = std::unique_ptr<mount, decltype(&unmount)>;
mount_ptr start(context &, PWSTR path, bool read_only, PSECURITY_DESCRIPTOR security);
} // namespace ssho::winfsp
