#pragma once

#include "mount_cache.hpp"
#include "mount_client.hpp"
#include "mount_loop.hpp"
#include "mount_options.hpp"
#include "mount_protocol.hpp"
#include "sfs_codec.hpp"

#include <boost/capy/ex/recycling_memory_resource.hpp>
#include <boost/capy/ex/thread_pool.hpp>
#include <algorithm>
#include <atomic>
#include <cerrno>
#include <chrono>
#include <cstring>
#include <functional>
#include <list>
#include <map>
#include <memory>
#include <memory_resource>
#include <span>
#include <mutex>
#include <stdexcept>
#include <stop_token>
#include <type_traits>

namespace ssho {
namespace mount_detail {
using namespace std::chrono_literals;
namespace msg = sfs::msg;
using file_id = sfs::fid;
using sfs::op;
using sfs::request;
using sfs::response;

inline opt<attrs> describe(response &r) {
    auto a = r.attributes();
    auto type = a.mode & 0170000;
    bool link = type == 0120000;
    if (type != 0040000 && type != 0100000 && !(link && expose_symlinks))
        return {};
    return attrs{a.size, a.mtime, type == 0040000, a.atime, a.mode & 07777, link, a.id};
}

inline int status(response &r) {
    auto code = r.number();
    switch (code) {
    case sfs::code::ok: return 0;
    case sfs::code::missing: return -ENOENT;
    case sfs::code::denied: return -EACCES;
    case sfs::code::exists: return -EEXIST;
    case sfs::code::is_directory: return -EISDIR;
    case sfs::code::unsupported: return -EOPNOTSUPP;
    default: return -EIO;
    }
}

// Short session-state updates run under this lock. Independent RPCs release
// it while waiting. Only the wire executor schedules individual tags.
class session_queue {
    std::mutex mutex;
    std::atomic_uint interactive{};
    static constexpr usize initial = 2 << 20, maximum = 16 << 20;
    usize read_window = initial, write_window = initial;

public:
    using lease = std::unique_lock<std::mutex>;
    enum class direction { read, write };

    bool pending() const { return interactive.load() != 0; }
    usize budget(direction op) const { return op == direction::read ? read_window : write_window; }

    void completed(direction op, usize bytes) {
        auto &window = op == direction::read ? read_window : write_window;
        if (pending()) window = initial;
        else if (bytes >= window) window = std::min(maximum, window * 2);
    }

    lease acquire(bool bulk = false) {
        if (bulk) return lease(mutex);
        ++interactive;
        lease guard(mutex);
        --interactive;
        read_window = write_window = initial;
        return guard;
    }
};

struct address { file_id base; str_view path; };

struct attachments {
    bool ssh, writable{}, windows_paths{}, leases{}, notifications{};
    str root{"/"}, home{"/"}, hostname;
    struct attachment { file_id id; str prefix; u64 root_qid; };
    u64 virtual_root{};
    named_object reference(address target) const;
    std::map<str, attachment, std::less<>> roots;
    bool has_scope(file_id id) const {
        return std::ranges::any_of(roots, [id](const auto &root) { return root.second.id == id; });
    }
    address locate(str_view path) const;
    str attached(str_view key, file_id id, response &);
};

class subscriptions {
    struct entry {
        str name;
        steady_clock::time_point deadline{};
        u32 tag{};
        std::shared_ptr<std::atomic_bool> dirty;
        bool pending{};
    };
    const attachments &mounts;
    mount_cache &cache;
    std::list<entry> dirs;
    std::atomic_bool changed{}, reset{};

public:
    subscriptions(const attachments &m, mount_cache &c) : mounts(m), cache(c) {}
    opt<request> prepare(str_view);
    u32 previous() const { return dirs.front().tag; }
    void apply();
    void invalidate();

    // The list node stays pinned while the executor installs the tag handler.
    struct opening {
        entry &target;
        u32 tag{};
        std::shared_ptr<std::atomic_bool> dirty;
    };
    opening begin();
    void acknowledge(opening &, mount_loop::rpc &, u32 tag, response &);
    void finish(opening &);
};
} // namespace mount_detail

struct mount_client::state {
    using response = mount_detail::response;
    using session_queue = mount_detail::session_queue;
    using file_id = mount_detail::file_id;
    struct transfer;
    class background_work {
        static constexpr unsigned concurrency = 4;
        state &remote;
        capy::thread_pool pool{concurrency};
        std::mutex mutex;
        directory_prefetch directories;
        unsigned active{};

        task<void> drain();

    public:
        explicit background_work(state &owner) : remote(owner) {}
        ~background_work();
        void schedule(const str &path, const listing &items);
    };
    using callback = std::function<void(u32, sfs::response &)>;

    mount_detail::attachments mounts;
    session_queue queue;
    mount_cache cache;
    mount_detail::subscriptions watches{mounts, cache};
    file_id next_fid{1};
    void bind_file(file &, file_id, file_id scope, name, const attrs &);
    int exchange(std::span<sfs::request>, const callback &, session_queue::lease * = nullptr);
    int call(sfs::request, const callback & = {}, session_queue::lease * = nullptr);
    int call(opt<sfs::request>, sfs::request, const callback &, session_queue::lease * = nullptr);
    template<class M, class Decode>
    auto query(session_queue::lease &guard, M request, Decode decode) -> expected<std::invoke_result_t<Decode, response &>, int> {
        std::invoke_result_t<Decode, response &> value{};
        int rc = call(request, [&](u32, response &r) { value = decode(r); }, &guard);
        if (rc) return std::unexpected(rc);
        return value;
    }

    using address = mount_detail::address;
    expected<address, int> resolve_name(name entry) const {
        if (!entry.dir) return mounts.locate(entry.path);
        if (!entry.dir->handle) return std::unexpected(-EBADF);
        if (entry.dir->impl != this) return std::unexpected(-EXDEV);
        if (entry.path.starts_with('/')) return std::unexpected(-EINVAL);
        return address{entry.dir->handle, entry.path};
    }
    named_object reference(name entry, address target) const {
        if (entry.dir) return {entry.dir->key(), target.path};
        return mounts.reference(target);
    }
    address route(address target) const { return target.base ? target : mounts.locate(target.path); }
    int update_attributes(address, attribute_update, attrs *, file *owner = nullptr);
    bool apply_changes() {
        if (!rpc.connected()) return false;
        watches.apply();
        return true;
    }
    static bool read_entries(response &, listing *, std::stop_token);
    int read_directory(session_queue::lease &, address, listing *, std::stop_token, opt<sfs::request>);
    list_result load_list(name, std::stop_token = {});
    // Stop workers, then the RPC listener, before destroying the state they use.
    mount_loop::rpc rpc;
    box<background_work> background;

    explicit state(mount_loop &);
    state(mount_loop &, ssh_channel_stream &);
};
} // namespace ssho
