#include "mount_session.hpp"
#include "snappy_frame.hpp"
#include <fcntl.h>

namespace ssho {
using namespace mount_detail;

namespace {
using std::span;

struct read_result {
    int count;
    bool eof;
    u64 version{};
};

read_result decode_read(response &r, std::span<char> dst, bool leases) {
    auto [bytes, compressed] = r.read<sfs::block>();
    usize size = bytes.size();
    if (compressed) {
        size = decompress_payload(bytes, dst);
        if (!size) throw std::runtime_error("invalid compressed block");
    } else if (size) {
        if (size > dst.size()) throw std::runtime_error("oversized block");
        std::memcpy(dst.data(), bytes.data(), size);
    }
    const auto version = leases ? r.number<u64>() : 0;
    const bool end = !r.body.empty();
    if (end && r.number<u8>() != 1) throw std::runtime_error("invalid end marker");
    return {int(size), !size || end, version};
}
} // namespace

int mount_client::open(name entry, file &out, int flags, unsigned mode, attrs *opened, read_range first) {
    if (!impl->mounts.writable && flags != O_RDONLY) return -EROFS;
    if (out) return -EBUSY;
    auto guard = impl->queue.acquire();
    const auto id = impl->next_fid++;
    auto resolved = impl->resolve_name(entry);
    if (!resolved) return resolved.error();
    auto target = *resolved;
    const auto scope = entry.dir ? entry.dir->scope : target.base;
    const auto parent = entry.dir ? str_view{} : mount_parent(entry.path);
    auto subscription = impl->watches.prepare(parent);
    const auto epoch = impl->cache.generation;
    u32 access = flags & O_RDWR ? sfs::read | sfs::write : flags & O_WRONLY ? sfs::write : sfs::read;
    if (flags & O_CREAT) access |= sfs::create;
    if (flags & O_EXCL) access |= sfs::exclusive;
    if (flags & O_TRUNC) access |= sfs::truncate;
    if (flags & O_APPEND) access |= sfs::append;
    opt<attrs> info;
    if (access != sfs::read || (impl->mounts.writable && !impl->mounts.leases)) first = {};
    first.count = std::min(first.count, transfer_block);
    const auto expiry = steady_clock::now() + read_lease;
    msg::openat req{target.base, id, access, mode, target.path, first};
    // The reader runs without the session lease. Only touch request-local data.
    vec<char> bytes;
    u64 version{};
    int rc = impl->call(std::move(subscription), std::move(req), [&](u32, response &r) {
        info = describe(r);
        if (!r.body.empty()) {
            if (!first.count) throw std::runtime_error("unexpected OPENAT data");
            bytes.resize(first.count);
            auto block = decode_read(r, bytes, impl->mounts.leases);
            bytes.resize(block.count);
            version = block.version;
        }
    }, &guard);
    if (flags & O_TRUNC) impl->cache.invalidate_reads();
    else if (flags & O_CREAT) ++impl->cache.generation;
    if (rc) return rc;
    // Detach can revoke the attachment while OPENAT is in flight.
    if (epoch != impl->cache.generation && scope && !impl->mounts.has_scope(scope))
        return -ENOENT;
    if (!info || info->directory) {
        impl->call(msg::clunk{id}, {}, &guard);
        return info ? -EISDIR : -EOPNOTSUPP;
    }
    impl->bind_file(out, id, scope, parent, *info, epoch);
    if (!bytes.empty() && impl->cache.can_publish(epoch, impl->mounts.writable, version, expiry))
        impl->cache.reads.publish(id, first.offset, std::move(bytes),
            impl->mounts.writable ? opt<size_t>(0) : std::nullopt, expiry, out.watch_path);
    if (opened) *opened = *info;
    return 0;
}

int mount_client::file::sync() {
    if (!handle) return -EBADF;
    auto guard = impl->queue.acquire();
    return impl->call(msg::fsync{handle}, {}, &guard);
}

mount_client::file::file(file &&other) noexcept
    : impl(other.impl), handle(std::exchange(other.handle, 0)), scope(other.scope),
      identity(other.identity), snapshot(other.snapshot), snapshot_epoch(other.snapshot_epoch),
      expires(other.expires), watch_path(std::move(other.watch_path)) {}

bool mount_client::file::same_object(const file &other) const {
    return handle && other.handle && impl == other.impl && key() == other.key();
}

mount_client::file::~file() {
    // Files belong to filesystem caller threads. Explicit close reports errors.
    try { close(); } catch (...) {}
}

int mount_client::file::close() {
    if (!handle) return 0;
    auto guard = impl->queue.acquire();
    const auto id = std::exchange(handle, 0);
    impl->cache.reads.forget(id);
    return impl->call(msg::clunk{id}, {}, &guard);
}

void mount_client::state::bind_file(file &out, file_id id, file_id scope, str_view parent,
                                    const attrs &info, u64 epoch) {
    out.impl = this;
    out.handle = id;
    out.scope = scope;
    out.identity = info.id;
    out.watch_path = mounts.writable ? str_view{} : parent;
    out.remember(info, epoch);
}

// Retain only the large compression scratch across windows.
struct mount_client::state::transfer {
    const mount_client::file &object;
    attrs *updated{};
    state &session = *object.impl;
    str encoded_write;

    template<class Byte>
    read_result window(u64 offset, span<Byte> data, session_queue::lease &guard);
};

template<class Byte>
auto mount_client::state::transfer::window(u64 offset, span<Byte> data,
                                            session_queue::lease &guard) -> read_result {
    constexpr bool writing = std::is_const_v<Byte>;
    constexpr auto op = writing ? session_queue::direction::write : session_queue::direction::read;
    // Bound per-call scratch storage on reverse mounts.
    auto limit = session.rpc.over_ssh() ? sfs::window : 8u;
    const auto remaining = data.size();
    const auto budget = session.queue.budget(op);
    if (writing || !session.rpc.over_ssh() || budget < transfer_block)
        data = data.first(std::min(data.size(), budget));
    std::pmr::vector<request> batch{capy::get_recycling_memory_resource()};
    batch.reserve(std::min<usize>(limit, (data.size() + transfer_block - 1) / transfer_block + !writing));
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
            const bool compressed = compress_payload(bytes, encoded_write);
            if (compressed) bytes = encoded_write;
            batch.push_back(sfs::write_at(object.handle, offset + sent, bytes, compressed,
                                          updated && sent + n == remaining));
        } else {
            batch.push_back(sfs::read_at(object.handle, offset + sent, u32(n)));
        }
        sent += n;
        if (session.queue.pending()) break;
    }
    if constexpr (writing) guard.lock();
    // Replies can arrive out of order. Only expose the contiguous prefix.
    arr<read_result, sfs::window> parts{};
    int failure{};
    int rc = session.exchange(batch, [&](u32 i, sfs::response &r) {
        if (r.kind == sfs::result::status) {
            auto code = r.number();
            if constexpr (writing) {
                if (code && !failure) failure = code == sfs::code::denied ? -EACCES : -EIO;
                if (!code && updated && sent == remaining && i + 1 == batch.size()) failure = -EIO;
            } else parts[i].count = -EIO;
            return;
        }
        if constexpr (writing) {
            auto info = describe(r);
            if (!updated || sent != remaining || i + 1 != batch.size() || !info ||
                info->id.path != object.identity.path) throw std::runtime_error("invalid WRITE attributes");
            *updated = *info;
        } else {
            auto dst = data.subspan(i * transfer_block);
            dst = dst.first(std::min<usize>(dst.size(), transfer_block));
            parts[i] = decode_read(r, dst, session.mounts.leases);
        }
    }, &guard);
    const auto blocks = batch.size() - prefix_size;
    if (rc) return {rc, false};
    if constexpr (writing) return {failure ? failure : int(sent), false};
    read_result prefix{0, false, parts.front().version};
    for (usize i = 0; i < blocks; ++i) {
        const auto &part = parts[i];
        if (part.count < 0) return prefix.count ? prefix : part;
        if (part.version != prefix.version) prefix.version = 0;
        prefix.count += part.count;
        prefix.eof = part.eof;
        if (part.eof || usize(part.count) < transfer_block) break;
    }
    return prefix;
}

int mount_client::file::write(u64 offset, const char *data, size_t size, attrs *updated) {
    if (!handle) return -EBADF;
    if (!impl->mounts.writable)
        return -EROFS;
    if (!size) return updated ? stat(*updated) : 0;
    state::transfer io{*this, updated};
    size_t done = 0;
    while (done < size) {
        auto guard = impl->queue.acquire(true);
        const auto epoch = impl->cache.generation;
        auto batch = io.window(offset + done, span(data + done, size - done), guard);
        if (batch.count < 0 || done + batch.count == size) {
            const bool current = epoch == impl->cache.generation;
            impl->cache.invalidate_reads();
            if (current && updated && batch.count >= 0) remember(*updated, impl->cache.generation);
        }
        if (batch.count < 0)
            return batch.count;
        impl->queue.completed(session_queue::direction::write, batch.count);
        done += batch.count;
    }
    return static_cast<int>(done);
}

int mount_client::file::read(u64 offset, char *out, size_t size) {
    if (!handle) return -EBADF;
    auto guard = impl->queue.acquire(size > 4096);
    if (!impl->apply_changes())
        return -EIO;
    const auto epoch = impl->cache.generation;
    vec<char> ahead;
    const auto requested = size;
    if (impl->cache.reads.copy(handle, offset, {out, size}))
        return static_cast<int>(size);
    size = impl->cache.reads.read_size(handle, offset, requested);
    if (impl->mounts.writable) impl->cache.reads.forget(handle);
    if (size > requested) ahead = impl->cache.reads.take_buffer(size);
    auto *dst = ahead.empty() ? out : ahead.data();
    state::transfer io{*this};
    size_t done = 0;
    const auto expiry = steady_clock::now() + read_lease;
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
    const bool publish = requested <= transfer_block &&
        impl->cache.can_publish(epoch, impl->mounts.writable, grant, expiry) && done >= 4096;
    if (!ahead.empty()) {
        const auto delivered = std::min(done, requested);
        std::copy_n(dst, delivered, out);
        if (publish) {
            ahead.resize(done);
            impl->cache.reads.publish(handle, offset, std::move(ahead), impl->mounts.writable ? opt<size_t>(delivered) : std::nullopt, expiry, watch_path);
        }
        return static_cast<int>(delivered);
    }
    if (publish) {
        if (impl->mounts.writable) impl->cache.reads.observe(handle, offset, done);
        else impl->cache.reads.remember(handle, offset, {out, done}, watch_path);
    }
    return static_cast<int>(done);
}
} // namespace ssho
