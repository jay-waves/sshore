#include "mount_session.hpp"
#include "snappy_frame.hpp"
#include <fcntl.h>

namespace ssho {
using namespace mount_detail;

int mount_client::open(name entry, file &out, int flags, unsigned mode, attrs *opened) {
    if (!impl->mounts.writable && flags != O_RDONLY) return -EROFS;
    if (out) return -EBUSY;
    auto guard = impl->queue.acquire();
    impl->drain_retired(guard);
    const auto id = impl->fids.next++;
    auto resolved = impl->resolve_name(entry);
    if (!resolved) return resolved.error();
    auto target = *resolved;
    const auto scope = entry.dir ? entry.dir->pin->scope : target.base;
    const auto parent = entry.dir ? str_view{} : mount_parent(entry.path);
    auto subscription = impl->watches.prepare(parent);
    const auto epoch = impl->cache.generation;
    u32 access = flags & O_RDWR ? sfs::read | sfs::write : flags & O_WRONLY ? sfs::write : sfs::read;
    if (flags & O_CREAT) access |= sfs::create;
    if (flags & O_EXCL) access |= sfs::exclusive;
    if (flags & O_TRUNC) access |= sfs::truncate;
    if (flags & O_APPEND) access |= sfs::append;
    opt<attrs> info;
    const bool preload = !impl->mounts.writable || (impl->mounts.leases && access == sfs::read);
    const auto expiry = steady_clock::now() + read_lease;
    if (preload) access |= sfs::prefetch;
    const auto previous = preload ? std::exchange(impl->fids.pending_close, 0) : 0;
    msg::openat req{target.base, id, access, mode, target.path, previous};
    // The reader runs without the session lease. Only touch request-local data.
    vec<char> bytes;
    u64 version{};
    int rc = impl->call(std::move(subscription), std::move(req), [&](u32, response &r) {
        info = describe(r);
        if (impl->mounts.leases) version = r.number<u64>();
        if (preload && !r.body.empty()) {
            if (!info || r.body.size() != info->filesize || r.body.size() > sfs::inline_limit)
                throw std::runtime_error("invalid inline file");
            bytes.assign(r.body.begin(), r.body.end());
            r.body = {};
        }
    }, &guard);
    if (flags & O_TRUNC) impl->cache.invalidate_reads();
    if (rc) return rc;
    // Detach can revoke the attachment while OPENAT is in flight.
    if (epoch != impl->cache.generation && scope && !impl->mounts.has_scope(scope))
        return -ENOENT;
    if (!info || info->directory) {
        impl->call(msg::clunk{id}, {}, &guard);
        return info ? -EISDIR : -EOPNOTSUPP;
    }
    impl->bind_file(out, id, scope, parent, *info, epoch);
    if (!bytes.empty() && epoch == impl->cache.generation) {
        if (!impl->mounts.writable) {
            impl->cache.reads.publish(id, 0, std::move(bytes), {}, {}, out.pin->watch_path);
            out.pin->inline_read = true;
        } else if (impl->cache.accept_grant(version) && steady_clock::now() < expiry) {
            impl->cache.reads.publish(id, 0, std::move(bytes), 0, expiry);
        }
    }
    if (opened) *opened = *info;
    return 0;
}

int mount_client::file::sync() {
    if (!pin) return -EBADF;
    auto guard = impl->queue.acquire();
    return impl->call(msg::fsync{pin->handle}, {}, &guard);
}

mount_client::file::file(file &&other) noexcept
    : impl(other.impl), pin(std::exchange(other.pin, nullptr)) {}

qid mount_client::file::id() const { return pin ? pin->identity : qid{}; }

bool mount_client::file::same_object(const file &other) const {
    return pin && other.pin && impl == other.impl && pin->key() == other.pin->key();
}

mount_client::file::~file() {
    if (pin) impl->fids.retire(pin);
}

void fid_lifetime::retire(fid_record *item) {
    {
        std::lock_guard lock(mutex);
        item->next = std::exchange(retired, item);
    }
    ready.notify_one();
}

int mount_client::file::close() {
    if (!pin) return 0;
    auto guard = impl->queue.acquire();
    const auto id = impl->release(std::exchange(pin, nullptr));
    return id ? impl->call(msg::clunk{id}, {}, &guard) : 0;
}

void mount_client::state::bind_file(file &out, file_id id, file_id scope, str_view parent,
                                    const attrs &info, u64 epoch) {
    auto &slot = fids.available ? *std::exchange(fids.available, fids.available->next)
                                : fids.storage.emplace_back();
    slot.handle = id;
    slot.scope = scope;
    slot.identity = info.id;
    slot.inline_read = false;
    slot.next = nullptr;
    out.impl = this;
    out.pin = &slot;
    if (mounts.writable) return;
    slot.watch_path = parent;
    if (epoch == cache.generation) cache.metadata.remember_inode(slot.key(), info, parent);
}

void mount_client::state::drain_retired(session_queue::lease &guard) {
    vec<request> transfers;
    const auto limit = rpc.over_ssh() ? sfs::window : 8u;
    fid_record *retired;
    {
        std::lock_guard lock(fids.mutex);
        retired = std::exchange(fids.retired, nullptr);
    }
    while (retired) {
        transfers.clear();
        while (retired && transfers.size() < limit) {
            if (auto id = release(std::exchange(retired, retired->next)))
                transfers.emplace_back(msg::clunk{id});
        }
        if (!transfers.empty())
            exchange(transfers, [](u32, response &r) { (void)status(r); }, &guard);
    }
}

// Copy the wire id before returning the slot. CLUNK can outlive its local record.
file_id mount_client::state::release(fid_record *item) {
    const auto id = item->handle;
    cache.reads.forget(id);
    const bool defer = item->inline_read && !fids.pending_close && mounts.has_scope(item->scope);
    item->next = std::exchange(fids.available, item);
    if (!defer) return id;
    fids.pending_close = id;
    return 0;
}

namespace {
using std::span;

// Drain every speculative reply, but expose only the contiguous prefix.
struct read_prefix {
    int count{};
    bool eof{}, gap{};

    void append(std::ptrdiff_t n, size_t requested, bool last) {
        if (gap)
            return;
        if (n < 0) {
            if (!count)
                count = -EIO;
            gap = true;
            return;
        }
        count += static_cast<int>(n);
        eof = !n || last;
        gap = eof || static_cast<size_t>(n) != requested;
    }
};
} // namespace

// One scratch area per filesystem call. Reuse capacity across windows, never
// across concurrent operations. Frames die after the router drops their tags.
struct mount_client::state::transfer {
    state &session;
    const fid_record &object;
    vec<request> batch;
    str encoded_write;

    struct result {
        int count;
        bool eof;
        u64 version{};
    };

    template<class Byte>
    result window(u64 offset, span<Byte> data, session_queue::lease &guard);
};

template<class Byte>
auto mount_client::state::transfer::window(u64 offset, span<Byte> data,
                                            session_queue::lease &guard) -> result {
    constexpr bool writing = std::is_const_v<Byte>;
    constexpr auto op = writing ? session_queue::direction::write : session_queue::direction::read;
    // Blocking pipes submit at most eight frames. Read requests and
    // write acknowledgements fit in the pipe while the other end is sending.
    auto limit = session.rpc.over_ssh() ? sfs::window : 8u;
    const auto budget = session.queue.budget(op);
    if (writing || !session.rpc.over_ssh() || budget < transfer_block)
        data = data.first(std::min(data.size(), budget));
    batch.reserve(std::clamp<usize>((data.size() + transfer_block - 1) / transfer_block, 8, limit));
    if constexpr (!writing) {
        if (auto sub = session.watches.prepare(object.watch_path)) batch.push_back(std::move(*sub));
    }
    if (!batch.empty() && session.watches.previous()) --limit;
    const auto prefix_size = batch.size();
    if constexpr (writing) guard.unlock();
    usize sent{};
    while (sent < data.size() && batch.size() < limit) {
        auto n = std::min<usize>(transfer_block, data.size() - sent);
        if constexpr (writing) {
            str_view bytes(data.data() + sent, n);
            if (compress_payload(bytes, encoded_write))
                batch.push_back(sfs::write_at(object.handle, offset + sent, encoded_write, true));
            else
                batch.push_back(sfs::write_at(object.handle, offset + sent, bytes));
        } else {
            batch.push_back(sfs::read_at(object.handle, offset + sent, u32(n)));
        }
        sent += n;
        if (session.queue.pending()) break;
    }
    if constexpr (writing) guard.lock();
    // Replies can arrive out of order. Only expose the contiguous prefix.
    arr<int, sfs::window> lengths{};
    arr<bool, sfs::window> ends{};
    int failure{};
    u64 version{};
    int rc = session.exchange(batch, [&](u32 i, sfs::response &r) {
        if (r.kind == sfs::result::status) {
            auto code = r.number();
            if constexpr (writing) {
                if (code && !failure) failure = code == sfs::code::denied ? -EACCES : -EIO;
            } else if (code != sfs::code::eof) lengths[i] = -EIO;
            return;
        }
        if constexpr (!writing) {
            auto dst = data.subspan(i * transfer_block);
            dst = dst.first(std::min<usize>(dst.size(), transfer_block));
            auto [bytes, compressed] = r.read<sfs::block>();
            if (compressed) {
                lengths[i] = int(decompress_payload(bytes, dst));
                if (!lengths[i]) throw std::runtime_error("invalid compressed block");
            } else {
                if (bytes.size() > dst.size()) throw std::runtime_error("oversized block");
                std::memcpy(dst.data(), bytes.data(), bytes.size());
                lengths[i] = int(bytes.size());
            }
            if (session.mounts.leases) version = r.number<u64>();
            if (!r.body.empty()) {
                if (r.number<u8>() != 1) throw std::runtime_error("invalid end marker");
                ends[i] = true;
            }
        }
    }, &guard);
    const auto blocks = batch.size() - prefix_size;
    batch.clear();
    if (rc) return {rc, false};
    if constexpr (writing) return {failure ? failure : int(sent), false};
    read_prefix prefix;
    for (usize i = 0; i < blocks; ++i)
        prefix.append(lengths[i], std::min<usize>(transfer_block, sent - i * transfer_block), ends[i]);
    return {prefix.count, prefix.eof, version};
}

int mount_client::file::write(u64 offset, const char *data, size_t size) {
    if (!pin) return -EBADF;
    if (!impl->mounts.writable)
        return -EROFS;
    state::transfer io{*impl, *pin};
    size_t done = 0;
    while (done < size) {
        auto guard = impl->queue.acquire(true);
        auto batch = io.window(offset + done, span(data + done, size - done), guard);
        if (batch.count < 0 || done + batch.count == size) impl->cache.invalidate_reads();
        if (batch.count < 0)
            return batch.count;
        impl->queue.completed(session_queue::direction::write, batch.count);
        done += batch.count;
    }
    return static_cast<int>(done);
}

int mount_client::file::read(u64 offset, char *out, size_t size) {
    if (!pin) return -EBADF;
    auto guard = impl->queue.acquire(size > 4096);
    if (!impl->apply_changes())
        return -EIO;
    const auto epoch = impl->cache.generation;
    vec<char> ahead;
    const auto requested = size;
    if (impl->cache.reads.copy(pin->handle, offset, {out, size}))
        return static_cast<int>(size);
    size = impl->cache.reads.read_size(pin->handle, offset, requested);
    if (impl->mounts.writable) impl->cache.reads.forget(pin->handle);
    if (size > requested) ahead = impl->cache.reads.take_buffer(size);
    auto *dst = ahead.empty() ? out : ahead.data();
    state::transfer io{*impl, *pin};
    size_t done = 0;
    const auto expiry = steady_clock::now() + read_lease;
    const bool leased = impl->mounts.leases && requested <= read_limit;
    u64 grant{};
    while (size) {
        const auto [n, eof, version] = io.window(offset + done, span(dst + done, size), guard);
        if (n <= 0) {
            if (!done) return n;
            break;
        }
        // A short read may need another RPC. All fragments must share one grant.
        if (!done) grant = version;
        else if (grant != version) grant = 0;
        if (size > 4096)
            impl->queue.completed(session_queue::direction::read, n);
        done += n;
        size -= n;
        if (eof || done >= requested)
            break;
        guard.unlock();
        guard = impl->queue.acquire(size > 4096);
    }
    const bool current = epoch == impl->cache.generation;
    const bool granted = leased && current && impl->cache.accept_grant(grant) && steady_clock::now() < expiry;
    const bool publish = done >= 4096 && current && (!impl->mounts.writable || granted);
    if (!ahead.empty()) {
        const auto delivered = std::min(done, requested);
        std::copy_n(dst, delivered, out);
        if (publish) {
            ahead.resize(done);
            impl->cache.reads.publish(pin->handle, offset, std::move(ahead), impl->mounts.writable ? opt<size_t>(delivered) : std::nullopt, expiry, pin->watch_path);
        }
        return static_cast<int>(delivered);
    }
    if (publish) {
        if (impl->mounts.writable) impl->cache.reads.observe(pin->handle, offset, done);
        else impl->cache.reads.remember(pin->handle, offset, {out, done}, pin->watch_path);
    }
    return static_cast<int>(done);
}
} // namespace ssho
