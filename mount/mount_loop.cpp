#include "mount_loop.hpp"
#include "sfs_client.hpp"
#include "ssh_channel_stream.hpp"
#include <atomic>
#include <semaphore>
#include <variant>

namespace ssho {
namespace {
struct pipe_reader {
    mount_loop &loop;
    task<results<usize>> read_some(capy::mutable_buffer dest) {
        if (loop.pipes.closed()) co_return {errors::operation_canceled, 0};
        if (loop.read_filter) co_return co_await loop.read_filter(loop.pipes, dest);
        co_return co_await loop.pipes.read_some(dest);
    }
};

struct pipe_stream {
    pipe_reader source;
    buffered_input<pipe_reader, 512> input{source};

    void cancel() { source.loop.pipes.cancel(); }
    auto read_some(const auto &buffers) { return input.read_some(buffers); }
    auto write_some(const auto &buffers) { return source.loop.pipes.write_some(buffers); }
};
} // namespace

struct mount_loop::rpc::impl {
    mount_loop &loop;
    pipe_stream pipe;
    std::variant<sfs::client<pipe_stream>, sfs::client<ssh_channel_stream>> peer;
    std::atomic_bool failed{};
    std::atomic<usize> readers{};
    std::stop_source reader_stop;
    std::binary_semaphore reader_done{0};
    bool listening{};

    explicit impl(mount_loop &loop)
        : loop(loop), pipe{{loop}}, peer(std::in_place_index<0>, pipe) {}
    impl(mount_loop &loop, ssh_channel_stream &ssh)
        : loop(loop), pipe{{loop}}, peer(std::in_place_index<1>, ssh) {}
};

mount_loop::rpc::rpc(mount_loop &loop) : link(std::make_unique<impl>(loop)) {}
mount_loop::rpc::rpc(mount_loop &loop, ssh_channel_stream &ssh)
    : link(std::make_unique<impl>(loop, ssh)) {}

mount_loop::rpc::~rpc() {
    if (link->listening) {
        link->reader_stop.request_stop();
        link->reader_done.acquire();
    }
}

bool mount_loop::rpc::connected() const { return !link->failed; }
bool mount_loop::rpc::over_ssh() const { return link->peer.index() == 1; }

void mount_loop::rpc::listen() {
    auto reader = std::visit([](auto &peer) { return peer.listen(); }, link->peer);
    capy::run_async(link->loop.context.get_executor(), link->reader_stop.get_token(),
                    [this](auto) noexcept {
        link->failed = true;
        link->reader_done.release();
    })(std::move(reader));
    link->listening = true;
}

void mount_loop::rpc::retain(u32 tag, std::function<void(sfs::response)> consume) {
    std::visit([&](auto &peer) { peer.retain(tag, std::move(consume)); }, link->peer);
}

bool mount_loop::rpc::exchange(std::span<sfs::request> batch,
                               std::function<void(u32, sfs::response)> consume,
                               usize depth, std::unique_lock<std::mutex> *shared) {
    const bool ssh = over_ssh();
    if (!ssh) shared = nullptr;
    auto &readers = link->readers;
    if (!shared) {
        // The caller holds admission. Earlier readers return their tickets
        // before reacquiring it, so a mutation cannot deadlock with them.
        for (auto n = readers.load(); n; n = readers.load()) readers.wait(n);
    }
    if (!connected()) return false;
    auto work = [&] {
        return std::visit([&](auto &peer) {
            return peer.exchange(batch, std::move(consume), !ssh, depth);
        }, link->peer);
    };
    std::binary_semaphore done{0};
    link->loop.submit_rpc(work, ssh, [this, &done](auto result) noexcept {
        if (operation_failed(result)) {
            link->failed = true;
            std::visit([](auto &peer) { peer.cancel(); }, link->peer);
        }
        done.release();
    });
    if (shared) {
        ++readers;
        shared->unlock();
    }
    done.acquire();
    if (shared) {
        if (--readers == 0) readers.notify_one();
        shared->lock();
    }
    return connected();
}
} // namespace ssho
