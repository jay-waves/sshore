#include "mount_state.hpp"
#include "snappy_frame.hpp"
#include <algorithm>
#include <cerrno>
#include <cstring>

namespace ssho {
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

template<class Byte>
auto mount_client::state::transfer_window(file_id file, u64 offset, span<Byte> data,
                                          session_queue::lease *owner) -> transfer_result {
    constexpr bool writing = std::is_const_v<Byte>;
    constexpr auto op = writing ? session_queue::direction::write : session_queue::direction::read;
    // Blocking pipes submit at most eight frames. Read requests and
    // write acknowledgements fit in the pipe while the other end is sending.
    auto limit = over_ssh() ? sfs::window : 8u;
    data = data.first(std::min(data.size(), queue.budget(op)));
    vec<sfs::request> local;
    auto &batch = owner && over_ssh() && writable ? local : transfers;
    batch.clear();
    batch.reserve(std::clamp<usize>((data.size() + transfer_block - 1) / transfer_block, 8, limit));
    if constexpr (!writing) {
        if (auto it = handle_dirs.find(file); it != handle_dirs.end())
            if (auto sub = watch(it->second)) batch.push_back(std::move(*sub));
    }
    const auto prefix_size = batch.size();
    usize sent{};
    while (sent < data.size() && batch.size() < limit) {
        auto n = std::min<usize>(transfer_block, data.size() - sent);
        if constexpr (writing) {
            str_view bytes(data.data() + sent, n);
            if (compress_payload(bytes, encoded_write))
                batch.push_back(sfs::write_at(file, offset + sent, encoded_write, true));
            else
                batch.push_back(sfs::write_at(file, offset + sent, bytes));
        } else {
            batch.push_back(sfs::read_at(file, offset + sent, u32(n)));
        }
        sent += n;
        if (queue.pending()) break;
    }
    arr<int, sfs::window> lengths{};
    arr<bool, sfs::window> ends{};
    int failure{};
    u64 version{};
    int rc = exchange(batch, [&](u32 i, sfs::response &r) {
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
            if (leases) version = r.number<u64>();
            if (!r.body.empty()) {
                if (r.number<u8>() != 1) throw std::runtime_error("invalid end marker");
                ends[i] = true;
            }
        }
    }, owner);
    const auto blocks = batch.size() - prefix_size;
    batch.clear();
    if (rc) return {rc, false};
    if constexpr (writing) return {failure ? failure : int(sent), false};
    read_prefix prefix;
    for (usize i = 0; i < blocks; ++i)
        prefix.append(lengths[i], std::min<usize>(transfer_block, sent - i * transfer_block), ends[i]);
    return {prefix.count, prefix.eof, version};
}

bool mount_client::state::accept_grant(u64 version) {
    if (!version || version < read_version) return false;
    if (version != read_version) {
        reads.clear();
        read_version = version;
    }
    return true;
}

void mount_client::state::invalidate_reads() {
    // Different handles and hard links may refer to the same file. Invalidate
    // before sending, including when only part of a batch ultimately succeeds.
    ++generation;
    reads.clear();
}

int mount_client::write(file_id handle, u64 offset, const char *data, size_t size) {
    if (!impl->writable)
        return -EROFS;
    size_t done = 0;
    while (done < size) {
        auto guard = impl->queue.acquire(true);
        impl->invalidate_reads();
        auto batch = impl->transfer_window(handle, offset + done, span(data + done, size - done));
        if (batch.count < 0)
            return batch.count;
        impl->queue.completed(session_queue::direction::write, batch.count);
        done += batch.count;
    }
    return static_cast<int>(done);
}

int mount_client::read(file_id handle, u64 offset, char *out, size_t size) {
    auto guard = impl->queue.acquire(size > 4096);
    if (!impl->poll_events())
        return -EIO;
    const auto epoch = impl->generation;
    vec<char> ahead;
    const auto requested = size;
    if (impl->reads.copy(handle, offset, {out, size}))
        return static_cast<int>(size);
    size = impl->reads.read_size(handle, offset, requested);
    if (impl->writable) impl->reads.forget(handle);
    if (size > requested) ahead = impl->reads.take_buffer(size);
    auto *dst = ahead.empty() ? out : ahead.data();
    size_t done = 0;
    const auto expiry = steady_clock::now() + read_lease;
    bool granted = !impl->writable;
    while (size) {
        const auto [n, eof, version] = impl->transfer_window(handle, offset + done, span(dst + done, size), &guard);
        if (n <= 0) {
            if (!done) return n;
            break;
        }
        if (impl->leases && epoch == impl->generation && requested <= read_limit)
            granted = impl->accept_grant(version) && steady_clock::now() < expiry;
        if (size > 4096)
            impl->queue.completed(session_queue::direction::read, n);
        done += n;
        size -= n;
        if (eof || done >= requested)
            break;
        impl->queue.yield(guard, size > 4096);
    }
    if (!ahead.empty()) {
        const auto delivered = std::min(done, requested);
        std::copy_n(dst, delivered, out);
        if (granted && epoch == impl->generation && done >= 4096) {
            ahead.resize(done);
            impl->reads.publish(handle, offset, std::move(ahead), impl->writable ? opt<size_t>(delivered) : std::nullopt, expiry);
        }
        return static_cast<int>(delivered);
    }
    if (granted && done >= 4096 && epoch == impl->generation) {
        if (impl->writable) impl->reads.observe(handle, offset, done);
        else impl->reads.remember(handle, offset, {out, done});
    }
    return static_cast<int>(done);
}

} // namespace ssho
