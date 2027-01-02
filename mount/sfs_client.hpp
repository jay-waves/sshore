#pragma once

#include "probes.hpp"
#include "sfs_codec.hpp"
#include "coroutines.hpp"
#include <boost/capy/ex/recycling_memory_resource.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/when_all.hpp>
#include <boost/capy/ex/async_event.hpp>
#include <boost/capy/ex/async_waker.hpp>
#include <boost/capy/ex/async_mutex.hpp>
#include <algorithm>
#include <functional>
#include <memory_resource>
#include <mutex>
#include <unordered_map>
#include <stdexcept>

namespace ssho::sfs {
// The executor owns the channel. Each caller retains its batch until its last reply.
// Run send and receive concurrently so a full pipe cannot deadlock a batch.
template<class Stream> class client {
    Stream &stream;
    hash_map<u32, std::function<void(response)>> streams;
    str packet;
    u32 next{first_tag};
    bool started{}, receiving{}, failed{};
    capy::async_mutex writer;
    capy::async_event capacity;

    struct flight {
        std::span<request> batch;
        u32 first;
        std::function<void(u32, response)> consume;
        usize left;
        capy::async_waker ready{};
        bool waiting{};
    };
    // Executor-owned. Batches group writes and join callers, tags route replies.
    // Keep one waiter per flight for failure and reader handoff.
    vec<flight *> active;
    struct route {
        flight *owner;
        u32 index;
    };
    std::pmr::unordered_map<u32, route> pending{capy::get_recycling_memory_resource()};

    struct registration {
        client &peer;
        flight &entry;
        bool complete{};

        ~registration() {
            std::erase(peer.active, &entry);
            if (complete) return;
            // Cancellation invalidates borrowed buffers before the frame disappears.
            for (u32 i = 0; i < entry.batch.size(); ++i)
                peer.pending.erase(entry.first + i);
            peer.fail();
        }
    };

    void fail() {
        if (failed) return;
        failed = true;
        capacity.set();
        stream.cancel();
        for (auto *f : active) if (f->waiting) f->ready.wake();
    }

    task<results<>> send(flight &self, usize depth) {
        // Leave a slot for metadata under bulk load. The executor is the sole
        // owner of pending. Never hold the writer while waiting for replies.
        const usize limit = depth < window ? window - 1 : window;
        for (usize i = 0; i < self.batch.size();) {
            auto available = [&]() -> usize {
                const auto outstanding = self.left - (self.batch.size() - i);
                if (pending.size() >= limit || outstanding >= depth) return 0;
                return std::min(limit - pending.size(), depth - outstanding);
            };
            while (!failed && !available()) {
                capacity.clear();
                auto [ec] = co_await capacity.wait();
                if (ec) co_return {ec};
            }
            if (failed) co_return {errors::io_error};
            auto [error] = co_await writer.lock();
            if (error) co_return {error};
            std::lock_guard lock(writer, std::adopt_lock);
            if (failed) co_return {errors::io_error};
            const auto end = std::min(self.batch.size(), i + available());
            // Register the entire admitted slice before the first write suspends.
            for (auto j = i; j < end; ++j)
                pending.emplace(self.first + u32(j), route{&self, u32(j)});
            for (; i < end; ++i) {
                auto &item = self.batch[i];
                const auto tag = self.first + u32(i);
                SSHO_PROBE(begin, rpc, item.code(), tag, item.size());
                auto bytes = item.frame(tag);
                auto [ec, n] = co_await capy::write(stream, capy::const_buffer(bytes.data(), bytes.size()));
                if (ec || n != bytes.size()) {
                    fail();
                    co_return {ec ? ec : errors::io_error};
                }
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
            if (!id || length < routing_size || length > max_frame)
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
            auto found = pending.find(id);
            if (found == pending.end()) {
                auto it = streams.find(id);
                if (it == streams.end() || (kind != result::chunk && kind != result::end && kind != result::status))
                    co_return {errors::protocol_error};
                it->second(response{kind, body});
                if (kind != result::chunk) streams.erase(it);
                continue;
            }
            const auto [target, index] = found->second;
            if (!accepts(target->batch[index].code(), kind))
                co_return {errors::protocol_error};
            target->consume(index, response{kind, body});
            if (kind != result::chunk) {
                SSHO_PROBE(end, rpc, target->batch[index].code(), id, length + 4);
                // WATCH acknowledgement transfers subsequent frames to streams.
                // Never resume a waiter until its borrowed response has been consumed.
                pending.erase(id);
                capacity.set();
                if (!--target->left && target->waiting) target->ready.wake();
            }
        }
        release.complete = true;
        co_return {error_code{}};
    }

public:
    explicit client(Stream &s) : stream(s) { pending.reserve(window); }

    void cancel() { fail(); }

    // Acknowledgement completes the opening batch. The retained handler owns
    // its captures until END, independently of the original request buffer.
    void retain(u32 tag, std::function<void(response)> consume) {
        if (!streams.emplace(tag, std::move(consume)).second)
            invalid_reply("duplicate stream tag");
    }

    task<results<>> listen() {
        flight reader{{}, 0, {}, 1};
        co_return co_await receive(reader);
    }

    task<results<>> exchange(std::span<request> batch, auto consume, usize depth = window) {
        if (failed || batch.empty() || batch.size() > window || !depth || depth > window)
            co_return {errors::invalid_argument};
        for (const auto &item : batch) {
            if (item.size() > max_frame + prefix_size || (item.code() == op::version) == started)
                co_return {errors::invalid_argument};
            started = true;
        }
        if (next > UINT32_MAX - batch.size()) {
            if (!active.empty() || !streams.empty()) co_return {errors::value_too_large};
            next = first_tag + 1;
        }
        flight self{batch, next, std::move(consume), batch.size()};
        next += u32(batch.size());
        active.push_back(&self);
        registration registered{*this, self};
        if (batch.size() == 1) {
            auto [sent] = co_await send(self, depth);
            if (sent) co_return {sent};
            auto [received] = co_await receive(self);
            if (received) co_return {received};
        } else {
            auto [ec, sent, received] = co_await capy::when_all(
                send(self, depth), receive(self));
            if (ec) co_return {ec};
        }
        registered.complete = true;
        co_return {error_code{}};
    }
};
} // namespace ssho::sfs
