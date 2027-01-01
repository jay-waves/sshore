#pragma once

#include "mount_client.hpp"
#include "mount_cache.hpp"
#include "mount_scheduler.hpp"
#include "sfs_packet.hpp"
#include <functional>
#include <list>

namespace ssho {
struct mount_client::state {
    bool over_ssh() const noexcept;
    struct connection;
    box<connection> wire;
    file_id inline_file{}, pending_close{};
    using callback = std::function<void(u32, sfs::response &)>;
    int exchange(std::span<sfs::request>, const callback &, session_queue::lease * = nullptr);
    int call(sfs::request, const callback & = {});
    int call(opt<sfs::request>, sfs::request, const callback &, session_queue::lease * = nullptr);
    void changed(str_view);
    str root{"/"}, home{"/"}, hostname;
    bool windows_paths{};
    bool writable{};
    session_queue queue;
    vec<sfs::request> transfers;
    str encoded_write;
    metadata_cache cache;
    struct subscription {
        str name;
        steady_clock::time_point deadline;
        bool confirmed{};
    };
    // An engaged list means watches were negotiated. Most recently used first.
    opt<std::list<subscription>> watches;
    hash_map<file_id, str> handle_dirs;
    u64 generation{}, read_version{};
    bool leases{};
    bool accept_grant(u64 version);
    bool poll_events();
    opt<sfs::request> watch(str_view);
    void watched(bool ok);
    void invalidate(str_view, bool include_parent = true);
    int read_directory(const str &, listing *, std::stop_token, opt<sfs::request>);
    list_result load_list(const str &, std::stop_token);
    filesystem_space volume{};
    steady_clock::time_point volume_expires{};
    read_cache<file_id> reads;
    void invalidate_reads();
    struct transfer_result {
        int count;
        bool eof;
        u64 version{};
    };
    template<class Byte>
    transfer_result transfer_window(file_id, u64 offset, std::span<Byte>, session_queue::lease * = nullptr);
    void read_identity(str_view identity);
    struct directory_prefetch;
    box<directory_prefetch> prefetch;
};
} // namespace ssho
