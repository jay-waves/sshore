#pragma once

#include "probes.hpp"
#include "sfs_codec.hpp"
#include "coroutines.hpp"
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/when_all.hpp>
#include <boost/capy/ex/async_waker.hpp>
#include <boost/capy/ex/async_mutex.hpp>
#include <bitset>
#include <functional>
#include <stdexcept>

namespace ssho::sfs {
// Replies borrow the receive buffer only for the duration of the callback.
[[noreturn]] inline void invalid_reply(const char *why) { throw std::runtime_error(why); }

struct response : reader<invalid_reply> {
    result kind;
    response(result kind, str_view body) : reader{body}, kind(kind) {}

    metadata attributes() {
        if (number() != snapshot_fields) invalid_reply("invalid shoreFS attributes");
        return read<metadata>();
    }
};

class request {
    str bytes;
public:
    template<class T> requires requires { T::opcode; }
    request(const T &message) {
        const auto size = header_size + wire_size(message);
        if (size > max_frame + prefix_size) throw std::length_error("shoreFS request too large");
        bytes.reserve(size);
        start_frame(bytes, u8(T::opcode));
        encode(bytes, message);
    }
    op code() const { return op(u8(bytes[prefix_size])); }
    usize size() const { return bytes.size(); }
    str_view frame(u32 id) {
        store_uint(bytes.data() + prefix_size + 1, id);
        finish_frame(bytes);
        return bytes;
    }
};

inline request hello(str_view root = {}, bool watch = false, bool compress = true, bool leases = false) {
    return msg::hello{root, u8(u8(watch) | (compress ? 2 : 0) | (leases ? 4 : 0))};
}
inline request lookup_request(lookup mode, str_view target) {
    return msg::lookup{u8(mode), target};
}
inline request open_file(str_view path, u32 flags, u32 mode = 0644, u64 release = 0) {
    return msg::open{flags, mode, path, release};
}
inline request read_at(u64 handle, u64 offset, u32 length) {
    if (length > transfer_block) throw std::length_error("mount read too large");
    return msg::read{handle, offset, length};
}
inline request write_at(u64 handle, u64 offset, str_view data, bool compressed = false) {
    if (data.size() > transfer_block) throw std::length_error("mount write too large");
    return msg::write{handle, offset, {data, compressed}};
}

// The executor owns the channel. Each caller retains its batch until its last reply.
// Run send and receive concurrently so a full pipe cannot deadlock a batch.
template<class Stream> class client {
    Stream &stream;
    std::function<void(str_view)> changed;
    str packet;
    u32 next{version};
    bool started{}, receiving{}, failed{};
    capy::async_mutex writer;

    struct flight {
        std::span<request> batch;
        u32 first;
        std::function<void(u32, response)> consume;
        usize left;
        std::bitset<window> done{};
        capy::async_waker ready{};
        bool waiting{};
    };
    vec<flight *> active;

    void fail() {
        if (failed) return;
        failed = true;
        stream.cancel();
        for (auto *f : active) if (f->waiting) f->ready.wake();
    }

    task<results<>> send(std::span<request> batch, u32 first) {
        auto [error, lock] = co_await writer.scoped_lock();
        if (error || failed) co_return {errors::io_error};
        for (auto &item : batch) {
            SSHO_PROBE(begin, rpc, item.code(), first, item.size());
            auto bytes = item.frame(first++);
            auto [ec, n] = co_await capy::write(stream, capy::const_buffer(bytes.data(), bytes.size()));
            if (ec || n != bytes.size()) {
                fail();
                co_return {ec ? ec : errors::io_error};
            }
        }
        co_return {error_code{}};
    }

    // One reader dispatches replies for every active caller. Hand off the
    // stream when our own batch finishes, even if other callers are still busy.
    task<results<>> receive(flight &self) {
        if (self.left && receiving && !failed) {
            self.waiting = true;
            auto [ec] = co_await self.ready.wait();
            self.waiting = false;
            if (ec) co_return {ec};
        }
        if (failed) co_return {errors::io_error};
        if (!self.left) co_return {error_code{}};
        receiving = true;
        struct handoff {
            client &peer;
            bool complete{};
            ~handoff() {
                if (!complete) {
                    peer.fail();
                    return;
                }
                // Keep the reader role reserved until the selected waiter resumes.
                for (auto *next : peer.active) {
                    if (next->waiting && next->left) {
                        next->ready.wake();
                        return;
                    }
                }
                peer.receiving = false;
            }
        } release{*this};
        while (self.left) {
            if (failed) co_return {errors::protocol_error};
            char header[header_size];
            auto [ec, n] = co_await capy::read(stream, capy::mutable_buffer(header, sizeof header));
            if (ec || n != sizeof header)
                co_return {ec ? ec : errors::protocol_error};
            auto length = load_uint<u32>(header);
            auto id = load_uint<u32>(header + prefix_size + 1);
            auto kind = result(u8(header[prefix_size]));
            bool event = !id && u8(kind) == directory_change && changed && self.first != version;
            if (length < routing_size || length > (event ? max_root + header_size : max_frame))
                co_return {errors::protocol_error};
            const auto size = length - routing_size;
            if (packet.size() < size) packet.resize(size);
            const str_view body(packet.data(), size);
            if (size) {
                auto [error, count] = co_await capy::read(stream,
                    capy::mutable_buffer(packet.data(), size));
                if (error || count != size)
                    co_return {error ? error : errors::protocol_error};
            }
            if (failed) co_return {errors::protocol_error};
            // A different caller can time out while the body is in flight.
            // Resolve its callback only after the last suspension point.
            flight *target = nullptr;
            for (auto *f : active)
                if (id - f->first < f->batch.size()) {
                    target = f;
                    break;
                }
            auto index = target ? id - target->first : 0;
            if (!event && (!target || target->done[index] || !accepts(target->batch[index].code(), kind)))
                co_return {errors::protocol_error};
            if (event) {
                response r{kind, body};
                auto path = r.string();
                r.finish();
                if (!path.empty() && !valid_export_path(path))
                    throw std::runtime_error("invalid watch path");
                changed(path);
                if (self.batch.empty()) break;
                continue;
            }
            target->consume(index, response{kind, body});
            if (kind != result::page) {
                SSHO_PROBE(end, rpc, target->batch[index].code(), id, length + 4);
                target->done.set(index);
                if (!--target->left && target->waiting) target->ready.wake();
            }
        }
        release.complete = true;
        co_return {error_code{}};
    }

public:
    explicit client(Stream &s, std::function<void(str_view)> notify = {})
        : stream(s), changed(std::move(notify)) {}
    // The owner checks transport readiness before draining an idle notification.
    task<results<>> read_event() {
        if (!changed || !started || failed || !active.empty())
            co_return {errors::invalid_argument};
        flight idle{{}, next, {}, 1};
        co_return co_await receive(idle);
    }

    task<results<>> exchange(std::span<request> batch, auto consume, bool serial = false) {
        if (failed || batch.empty() || batch.size() > window || (!started && batch.size() != 1))
            co_return {errors::invalid_argument};
        for (const auto &item : batch)
            if (item.size() > max_frame + prefix_size || (item.code() == op::hello) == started)
                co_return {errors::invalid_argument};
        started = true;
        if (next > UINT32_MAX - batch.size()) {
            if (!active.empty()) co_return {errors::value_too_large};
            next = version + 1;
        }
        flight self{batch, next, std::move(consume), batch.size()};
        next += u32(batch.size());
        // Remove the borrowed flight before the coroutine frame can disappear,
        // including when a consumer throws or a sibling cancels the exchange.
        active.push_back(&self);
        struct registration {
            client &peer;
            flight &entry;
            bool complete{};
            ~registration() {
                std::erase(peer.active, &entry);
                if (!complete) peer.fail();
            }
        } registered{*this, self};
        if (serial || batch.size() == 1) {
            auto [sent] = co_await send(batch, self.first);
            if (sent) co_return {sent};
            auto [received] = co_await receive(self);
            if (received) co_return {received};
        } else {
            auto [ec, sent, received] = co_await capy::when_all(
                send(batch, self.first), receive(self));
            if (ec) co_return {ec};
        }
        registered.complete = true;
        co_return {error_code{}};
    }
};
} // namespace ssho::sfs
