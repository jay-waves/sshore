#include "mount_sftp.hpp"
#include "snappy_frame.hpp"
#include <libssh/sftp.h>
#include <boost/capy/ex/run_async.hpp>
#include <boost/capy/when_any.hpp>
#include <boost/corosio/delay.hpp>
#include <algorithm>
#include <cerrno>
#include <chrono>
#include <concepts>
#include <cstddef>
#include <type_traits>

namespace ssho {
namespace {
using namespace std::chrono_literals;
using std::span;

task<results<>> readable(csio::tcp_socket &socket) {
    auto [ec] = co_await socket.wait(csio::wait_type::read);
    co_return {ec};
}

task<results<>> deadline(steady_clock::time_point expires) {
    auto [ec] = co_await csio::delay(expires);
    co_return {ec};
}

// Mutable buffers receive reads. Const buffers supply writes.
struct request {
    box<sftp_aio_struct, decltype(&sftp_aio_free)> aio{nullptr, sftp_aio_free};
    size_t length{};

    auto submit(sftp_file file, span<char> dst, str &) {
        return sftp_aio_begin_read(file, dst.size(), std::out_ptr(aio));
    }

    auto submit(sftp_file file, span<const char> src, str &encoded) {
        if (file->sftp->ssho_decode && compress_payload({src.data(), src.size()}, encoded))
            return ssho_aio_begin_write(file, encoded.data(), src.size(), u32(encoded.size()), std::out_ptr(aio));
        return sftp_aio_begin_write(file, src.data(), src.size(), std::out_ptr(aio));
    }

    auto receive(char *dst) { return sftp_aio_wait_read(std::inout_ptr(aio), dst, length); }
    auto receive(const char *) { return sftp_aio_wait_write(std::inout_ptr(aio)); }
};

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

// Bound request count separately from bytes for peers advertising tiny blocks.
// The blocking stdio peer must be able to return replies while we submit.
template<class Byte>
task<sftp_mount::transfer_result> sftp_mount::transfer_window(sftp_file file, u64 offset, span<Byte> data) {
    constexpr bool writing = std::is_const_v<Byte>;
    const auto block = writing ? write_block : read_block;
    constexpr auto op = writing ? session_queue::direction::write : session_queue::direction::read;
    data = data.first(std::min(data.size(), queue.budget(op)));
    if (data.empty())
        co_return transfer_result{};
    const auto expires = steady_clock::now() + 30s;
    const auto count = std::min<usize>((data.size() + block - 1) / block, socket ? 256 : 64);
    // The common 2 MiB native batch fits inline. Avoid initializing 256
    // smart pointers for each small filesystem read.
    arr<request, 8> inline_requests{};
    vec<request> large;
    if (count > inline_requests.size())
        large.resize(count);
    auto batch = large.empty() ? span(inline_requests).first(count) : span(large);
    if (sftp_seek64(file, offset) != SSH_OK)
        co_return transfer_result{-EIO, false};
    size_t sent = 0;
    int failure = 0;
    for (auto &req : batch) {
        if (sent == data.size() || (sent && queue.pending()))
            break;
        const auto length = std::min<usize>(block, data.size() - sent);
        const auto n = req.submit(file, data.subspan(sent, length), encoded_write);
        if (n <= 0) {
            // A partially sent frame cannot be resumed. Do not wait for earlier
            // acknowledgements on a stream the peer may already have abandoned.
            if (file->sftp->write_failed) {
                if (socket)
                    (void)socket->shutdown(csio::shutdown_both);
                co_return transfer_result{-EIO, false};
            }
            failure = error();
            break;
        }
        req.length = static_cast<size_t>(n);
        sent += req.length;
    }
    if (!sent)
        co_return transfer_result{failure, false};

    read_prefix prefix;
    for (auto &req : batch) {
        if (!req.aio)
            break;
        auto n = req.receive(data.data());
        while (n == SSH_AGAIN) {
            if (!socket)
                co_return transfer_result{-EIO, false};
            // when_any returns index 1 for the first successful awaitable.
            auto ready = co_await capy::when_any(readable(*socket), deadline(expires));
            if (ready.index() != 1 || steady_clock::now() >= expires) {
                // Abandoned IDs must never accumulate on a reused connection.
                (void)socket->shutdown(csio::shutdown_both);
                co_return transfer_result{-EIO, false};
            }
            n = req.receive(data.data());
        }
        if constexpr (writing) {
            // Drain all acknowledgements without replaying an uncertain write.
            if (!failure && (n < 0 || static_cast<size_t>(n) != req.length))
                failure = n < 0 ? error() : -EIO;
        } else {
            prefix.append(n, req.length, file->ssho_read_end);
            data = data.subspan(req.length);
        }
    }
    if constexpr (writing)
        co_return transfer_result{failure ? failure : static_cast<int>(sent), false};
    co_return transfer_result{prefix.count, prefix.eof};
}

// FUSE and WinFsp require a synchronous result. Only the session owner drives the context.
sftp_mount::transfer_result sftp_mount::run_batch(task<transfer_result> operation) {
    transfer_result batch{-EIO, false};
    capy::run_async(context.get_executor(), [&batch](auto result) noexcept {
        if constexpr (std::same_as<decltype(result), transfer_result>)
            batch = result;
    })(std::move(operation));
    context.run();
    context.restart();
    return batch;
}

int sftp_mount::write(sftp_file handle, u64 offset, const char *data, size_t size) {
    if (!writable)
        return -EROFS;
    size_t done = 0;
    while (done < size) {
        auto guard = queue.acquire(true);
        auto batch = run_batch(transfer_window(handle, offset + done, span(data + done, size - done)));
        if (batch.count < 0)
            return batch.count;
        queue.completed(session_queue::direction::write, batch.count);
        ++stats.write_batches;
        stats.write_bytes += batch.count;
        done += batch.count;
    }
    return static_cast<int>(done);
}

int sftp_mount::read(sftp_file handle, u64 offset, char *out, size_t size) {
    auto guard = queue.acquire(size > 4096);
    if (!poll_events())
        return -EIO;
    const auto epoch = generation;
    if (!writable && reads.copy(handle, offset, {out, size})) {
        ++stats.read_hits;
        return static_cast<int>(size);
    }
    if (auto it = handle_dirs.find(handle); it != handle_dirs.end())
        watch(it->second, true);
    int done = 0;
    while (size) {
        ++stats.batches;
        const auto [n, eof] = run_batch(transfer_window(handle, offset + done, span(out + done, size)));
        if (n < 0)
            return done ? done : n;
        if (!n)
            break;
        if (size > 4096)
            queue.completed(session_queue::direction::read, n);
        done += n;
        stats.read_bytes += n;
        size -= n;
        if (eof)
            break;
        if (size)
            queue.yield(guard, size > 4096);
    }
    if (!writable && epoch == generation)
        reads.remember(handle, offset, {out, static_cast<size_t>(done)});
    return done;
}

} // namespace ssho
