#include "mount_client.hpp"
#include "snappy_frame.hpp"
#include "fs_rpc_client.hpp"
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
mount_client::transfer_result mount_client::transfer_window(file_id file, u64 offset, span<Byte> data,
                                                             session_queue::lease *owner) {
    constexpr bool writing = std::is_const_v<Byte>;
    constexpr auto op = writing ? session_queue::direction::write : session_queue::direction::read;
    // Blocking pipes submit at most eight frames. Read requests and
    // write acknowledgements fit in the pipe while the other end is sending.
    auto limit = over_ssh() ? rpc::window : 8u;
    data = data.first(std::min(data.size(), queue.budget(op)));
    vec<rpc::request> local;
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
                batch.emplace_back(rpc::op::write).wide(file).wide(offset + sent)
                    .payload(encoded_write, snappy_flag);
            else
                batch.push_back(rpc::write_at(file, offset + sent, bytes));
        } else {
            batch.push_back(rpc::read_at(file, offset + sent, u32(n)));
        }
        sent += n;
        if (queue.pending()) break;
    }
    arr<int, rpc::window> lengths{};
    arr<bool, rpc::window> ends{};
    int failure{};
    u64 version{};
    int rc = exchange(batch, [&](u32 i, rpc::response &r) {
        if (r.kind == rpc::result::status) {
            auto code = r.number();
            if constexpr (writing) {
                if (code && !failure) failure = code == rpc::code::denied ? -EACCES : -EIO;
            } else if (code != rpc::code::eof) lengths[i] = -EIO;
            return;
        }
        if constexpr (!writing) {
            auto dst = data.subspan(i * transfer_block);
            dst = dst.first(std::min<usize>(dst.size(), transfer_block));
            auto length = r.number();
            auto bytes = r.take(length & ~snappy_flag);
            if (length & snappy_flag) {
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

bool mount_client::accept_grant(u64 version) {
    if (!version || version < read_version) return false;
    if (version != read_version) {
        reads.clear();
        read_version = version;
    }
    return true;
}

void mount_client::invalidate_reads() {
    // Different handles and hard links may refer to the same file. Invalidate
    // before sending, including when only part of a batch ultimately succeeds.
    ++generation;
    reads.clear();
}

int mount_client::write(file_id handle, u64 offset, const char *data, size_t size) {
    if (!writable)
        return -EROFS;
    size_t done = 0;
    while (done < size) {
        auto guard = queue.acquire(true);
        invalidate_reads();
        auto batch = transfer_window(handle, offset + done, span(data + done, size - done));
        if (batch.count < 0)
            return batch.count;
        queue.completed(session_queue::direction::write, batch.count);
        done += batch.count;
    }
    return static_cast<int>(done);
}

int mount_client::read(file_id handle, u64 offset, char *out, size_t size) {
    auto guard = queue.acquire(size > 4096);
    if (!poll_events())
        return -EIO;
    const auto epoch = generation;
    vec<char> ahead;
    const auto requested = size;
    if (reads.copy(handle, offset, {out, size}))
        return static_cast<int>(size);
    size = reads.read_size(handle, offset, requested);
    if (writable) reads.forget(handle);
    if (size > requested) ahead = reads.take_buffer(size);
    auto *dst = ahead.empty() ? out : ahead.data();
    size_t done = 0;
    const auto expiry = steady_clock::now() + read_lease;
    bool granted = !writable;
    while (size) {
        const auto [n, eof, version] = transfer_window(handle, offset + done, span(dst + done, size), &guard);
        if (n <= 0) {
            if (!done) return n;
            break;
        }
        if (leases && epoch == generation && requested <= read_limit)
            granted = accept_grant(version) && steady_clock::now() < expiry;
        if (size > 4096)
            queue.completed(session_queue::direction::read, n);
        done += n;
        size -= n;
        if (eof || done >= requested)
            break;
        queue.yield(guard, size > 4096);
    }
    if (!ahead.empty()) {
        const auto delivered = std::min(done, requested);
        std::copy_n(dst, delivered, out);
        if (granted && epoch == generation && done >= 4096) {
            ahead.resize(done);
            reads.publish(handle, offset, std::move(ahead), writable ? opt<size_t>(delivered) : std::nullopt, expiry);
        }
        return static_cast<int>(delivered);
    }
    if (granted && done >= 4096 && epoch == generation) {
        if (writable) reads.observe(handle, offset, done);
        else reads.remember(handle, offset, {out, done});
    }
    return static_cast<int>(done);
}

} // namespace ssho
