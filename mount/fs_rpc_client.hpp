#pragma once

#include "probes.hpp"
#include "byte_order.hpp"
#include "coroutines.hpp"
#include "fs_rpc.hpp"
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>
#include <boost/capy/when_all.hpp>
#include <boost/capy/ex/async_event.hpp>
#include <boost/capy/ex/async_mutex.hpp>
#include <bitset>
#include <functional>
#include <stdexcept>

namespace ssho::rpc {
// Replies borrow the receive buffer only for the duration of the callback.
struct response {
    result kind;
    str_view body;

    str_view take(usize n) {
        if (n > body.size()) throw std::runtime_error("truncated mount reply");
        auto value = body.substr(0, n);
        body.remove_prefix(n);
        return value;
    }
    template<class T = u32> T number() { return load_uint<T>(take(sizeof(T)).data()); }
    str_view string() { return take(number()); }
    struct metadata { u64 size; u32 mode, atime, mtime; };
    metadata attributes() {
        if (number() != snapshot_fields) throw std::runtime_error("invalid mount attributes");
        return {number<u64>(), number(), number(), number()};
    }
    void finish() const {
        if (!body.empty()) throw std::runtime_error("trailing mount reply data");
    }
};

class request {
    str bytes = str(9, 0);
public:
    explicit request(op code, usize capacity = 0) {
        if (capacity) bytes.reserve(capacity);
        bytes[4] = char(code);
    }
    op code() const { return op(u8(bytes[4])); }
    request &byte(u8 value) {
        bytes.push_back(char(value));
        return *this;
    }
    request &number(u32 value) {
        value = byte_order<std::endian::big>(value);
        bytes.append(reinterpret_cast<const char *>(&value), sizeof value);
        return *this;
    }
    request &wide(u64 value) { return number(u32(value >> 32)).number(u32(value)); }
    request &string(str_view value) {
        if (value.size() > max_frame - 4 || bytes.size() > max_frame - value.size())
            throw std::length_error("mount request too large");
        number(u32(value.size()));
        bytes.append(value);
        return *this;
    }
    request &payload(str_view data, u32 flag) {
        number(u32(data.size()) | flag);
        bytes.append(data);
        return *this;
    }
    usize size() const { return bytes.size(); }
    capy::const_buffer frame(u32 id) {
        SSHO_ZONE("Mount request", code());
        store_uint(bytes.data(), u32(bytes.size() - 4));
        store_uint(bytes.data() + 5, id);
        return {bytes.data(), bytes.size()};
    }
};

inline request hello(str_view root = {}, bool watch = false, bool compress = true, bool leases = false) {
    request r(op::hello);
    r.string(root).byte(u8(watch) | (compress ? 2 : 0) | (leases ? 4 : 0));
    return r;
}
inline request lookup_request(lookup mode, str_view target) {
    request r(op::lookup);
    r.byte(u8(mode)).string(target);
    return r;
}
inline request open_file(str_view path, u32 flags, u32 mode = 0644, u64 release = 0) {
    request r(op::open, 9 + 12 + path.size() + ((flags & prefetch) ? 8 : 0));
    r.number(flags).number(mode).string(path);
    if (flags & prefetch) r.wide(release);
    return r;
}
inline request read_at(u64 handle, u64 offset, u32 length) {
    if (length > transfer_block) throw std::length_error("mount read too large");
    request r(op::read);
    r.wide(handle).wide(offset).number(length);
    return r;
}
inline request write_at(u64 handle, u64 offset, str_view data) {
    if (data.size() > transfer_block) throw std::length_error("mount write too large");
    request r(op::write);
    r.wide(handle).wide(offset).string(data);
    return r;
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
    capy::async_event progress;

    struct flight {
        std::span<request> batch;
        u32 first;
        std::function<void(u32, response)> consume;
        usize left;
        std::bitset<window> done{};
    };
    vec<flight *> active;

    void fail() {
        failed = true;
        stream.cancel();
        progress.set();
    }

    task<results<>> send(std::span<request> batch, u32 first) {
        auto [error, lock] = co_await writer.scoped_lock();
        if (error || failed) co_return {std::make_error_code(std::errc::io_error)};
        for (auto &item : batch) {
            SSHO_PROBE(begin, rpc, item.code(), first, item.size());
            auto bytes = item.frame(first++);
            auto [ec, n] = co_await capy::write(stream, bytes);
            if (ec || n != bytes.size()) {
                fail();
                co_return {ec ? ec : std::make_error_code(std::errc::io_error)};
            }
        }
        co_return {error_code{}};
    }

    // One reader dispatches replies for every active caller. Hand off the
    // stream when our own batch finishes, even if other callers are still busy.
    task<results<>> receive(flight &self) {
        const auto invalid = std::make_error_code(std::errc::protocol_error);
        while (self.left && receiving && !failed) {
            progress.clear();
            auto [ec] = co_await progress.wait();
            if (ec) co_return {ec};
        }
        if (failed) co_return {std::make_error_code(std::errc::io_error)};
        if (!self.left) co_return {error_code{}};
        receiving = true;
        struct handoff {
            client &peer;
            ~handoff() {
                peer.receiving = false;
                peer.progress.set();
            }
        } release{*this};
        while (self.left) {
            if (failed) co_return {invalid};
            char header[9];
            auto [ec, n] = co_await capy::read(stream, capy::mutable_buffer(header, sizeof header));
            if (ec || n != sizeof header) {
                fail();
                co_return {ec ? ec : invalid};
            }
            auto length = load_uint<u32>(header);
            auto id = load_uint<u32>(header + 5);
            auto kind = result(u8(header[4]));
            bool event = !id && u8(kind) == directory_change && changed && self.first != version;
            if (length < 5 || length > (event ? max_root + 9 : max_frame)) {
                fail();
                co_return {invalid};
            }
            const auto size = length - 5;
            if (packet.size() < size) packet.resize(size);
            const str_view body(packet.data(), size);
            if (size) {
                auto [error, count] = co_await capy::read(stream,
                    capy::mutable_buffer(packet.data(), size));
                if (error || count != size) {
                    fail();
                    co_return {error ? error : invalid};
                }
            }
            if (failed) co_return {invalid};
            // A different caller can time out while the body is in flight.
            // Resolve its callback only after the last suspension point.
            flight *target = nullptr;
            for (auto *f : active)
                if (id - f->first < f->batch.size()) {
                    target = f;
                    break;
                }
            auto index = target ? id - target->first : 0;
            if (!event && (!target || target->done[index] || !accepts(target->batch[index].code(), kind))) {
                fail();
                co_return {invalid};
            }
            try {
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
                SSHO_ZONE("Mount reply", target->batch[index].code());
                target->consume(index, response{kind, body});
            } catch (...) {
                fail();
                throw;
            }
            if (kind != result::page) {
                SSHO_PROBE(end, rpc, target->batch[index].code(), id, length + 4);
                target->done.set(index);
                if (!--target->left && target != &self) progress.set();
            }
        }
        co_return {error_code{}};
    }

public:
    explicit client(Stream &s, std::function<void(str_view)> notify = {})
        : stream(s), changed(std::move(notify)) {}
    // The owner checks transport readiness before draining an idle notification.
    task<results<>> read_event() {
        if (!changed || !started || failed || !active.empty())
            co_return {std::make_error_code(std::errc::invalid_argument)};
        flight idle{{}, next, {}, 1};
        co_return co_await receive(idle);
    }

    task<results<>> exchange(std::span<request> batch, auto consume, bool serial = false) {
        if (failed || batch.empty() || batch.size() > window || (!started && batch.size() != 1))
            co_return {std::make_error_code(std::errc::invalid_argument)};
        for (const auto &item : batch)
            if (item.size() > max_frame + 4 || (item.code() == op::hello) == started)
                co_return {std::make_error_code(std::errc::invalid_argument)};
        started = true;
        if (next > UINT32_MAX - batch.size()) {
            if (!active.empty()) co_return {std::make_error_code(std::errc::value_too_large)};
            next = version + 1;
        }
        flight self{batch, next, std::move(consume), batch.size()};
        next += u32(batch.size());
        active.push_back(&self);
        error_code ec;
        try {
            if (serial || batch.size() == 1) {
                auto [sent] = co_await send(batch, self.first);
                ec = sent;
                if (!ec) {
                    auto [received] = co_await receive(self);
                    ec = received;
                }
            } else {
                auto [error, sent, received] = co_await capy::when_all(
                    send(batch, self.first), receive(self));
                ec = error;
            }
        } catch (...) {
            std::erase(active, &self);
            fail();
            throw;
        }
        std::erase(active, &self);
        if (ec) fail();
        co_return {ec};
    }
};
} // namespace ssho::rpc
