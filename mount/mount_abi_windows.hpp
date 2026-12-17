#pragma once

namespace {
// Synchronous ABI shared with internal/mnt/sftp/dispatch_windows.go. All pointers
// in a request are borrowed for the duration of one callback.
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
static_assert(sizeof(request) == 88);
using callback = NTSTATUS (*)(ULONG_PTR, request *);

struct volume_reply {
    UINT64 total, free;
    WCHAR label[32];
};

struct directory_entry {
    metadata info;
    UINT32 offset, length;
};
static_assert(sizeof(directory_entry) == 32);

} // namespace
