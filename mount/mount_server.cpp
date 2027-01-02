#include "mount_server.hpp"
#include "mount_io.hpp"
#include "byte_order.hpp"
#include "sfs_session.hpp"
#include "export_watch.hpp"
#include "mount_protocol.hpp"
#include "probes.hpp"
#include "sfs.hpp"
#include "sfs_codec.hpp"
#include "snappy_frame.hpp"
#include "ssh_channel_stream.hpp"
#include "stdio_stream.hpp"

#include <boost/capy/cond.hpp>
#include <boost/capy/ex/async_event.hpp>
#include <boost/capy/ex/async_mutex.hpp>
#include <boost/capy/ex/run.hpp>
#include <boost/capy/ex/thread_pool.hpp>
#include <boost/capy/io/any_read_stream.hpp>
#include <boost/capy/io/any_write_stream.hpp>
#include <boost/capy/io/read.hpp>
#include <boost/capy/io/write.hpp>

#include <algorithm>
#include <bit>
#include <cstring>
#include <filesystem>
#include <functional>
#include <mutex>
#include <iostream>
#include <memory>
#include <stdexcept>
#include <thread>
#include <type_traits>
#include <utility>

namespace {
using namespace ssho;
using namespace ssho::export_server;

// The session executor owns both directions, including reverse SSH.
class export_link {
    ssh_channel_stream *channel{};
    opt<stdio_stream> pipes;
    capy::any_read_stream input;
    capy::any_write_stream output;
    buffered_input<capy::any_read_stream, 4096> buffered{input};
    capy::async_mutex writer;
    bool announced{}, write_failed{};

public:
    csio::io_context &context;
    export_link(csio::io_context &ctx, ssh_channel_stream &stream)
        : channel(&stream), input(&stream), output(&stream), context(ctx) {}

    explicit export_link(csio::io_context &ctx, bool input_only = false) : context(ctx) {
        pipes.emplace(ctx, input_only);
        input = capy::any_read_stream(&*pipes);
        if (!input_only) output = capy::any_write_stream(&*pipes);
    }

    bool announce(str_view point) {
        if (!channel || announced || !valid_mount_root(point))
            return false;
        std::cout << "ready " << point << std::endl;
        announced = true;
        return true;
    }

    task<bool> read(char *dest, usize size) {
        auto [ec, n] = co_await capy::read(buffered, capy::mutable_buffer(dest, size));
        if (ec == capy::cond::eof && !n) co_return false;
        if (ec || n != size) throw std::ios_base::failure("Incomplete mount frame");
        co_return true;
    }

    task<void> write(str_view data) {
        auto [error] = co_await writer.lock();
        if (error) throw std::system_error(error);
        std::lock_guard lock(writer, std::adopt_lock);
        if (write_failed) throw std::ios_base::failure("Mount output closed");
        // Never append another frame after a partial write, even during cancellation.
        write_failed = true;
        auto [ec, n] = co_await capy::write(output, capy::const_buffer(data.data(), data.size()));
        if (ec || n != data.size()) throw std::ios_base::failure("Cannot write mount frame");
        write_failed = false;
    }

    int finish() {
        return channel ? channel->finish(announced ? 0 : 1) : 0;
    }
};

[[noreturn]] void malformed(const char *) { throw failure{code::malformed}; }
using input = sfs::reader<malformed>;

task<void> register_mount(export_link &);

// Only the server sees packet cursors, request IDs and the executor. A handler
// returns void for OK, a value for an extended result, or a custom frame.
struct rpc_server {
    enum class source { local, direct, reverse };
    export_link &link;
    sfs_session &service;
    bool snappy{};
    str decoded_write;

    rpc_server(export_link &link, sfs_session &service) : link(link), service(service) {}

    static reply respond(auto &&operation) try {
        return operation();
    } catch (failure e) {
        return status(e.code);
    } catch (const std::system_error &e) {
        return error_reply(e.code());
    }

    static reply error_reply(std::error_code ec) {
        return status(ec == std::errc::no_such_file_or_directory ? code::missing :
                      ec == std::errc::file_exists ? code::exists :
                      ec == std::errc::is_a_directory ? code::is_directory :
                      ec == std::errc::permission_denied ? code::denied : code::failure);
    }

    static reply read_reply(const read_job &job, bool compress, str storage = {}) {
        reply out(job.opened ? sfs::result::attrs : sfs::result::data, std::move(storage));
        if (job.opened) {
            out.add(*job.opened);
            if (!job.range.count) return out;
        }
        const auto start = out.data.size();
        try {
            job.append_to(out);
            if (compress) out.compress(start);
        } catch (const std::system_error &e) {
            if (!job.opened) return error_reply(e.code());
            // OPENAT succeeded. Omit the failed first read and keep the fid usable.
            out.data.resize(start);
        }
        return out;
    }

    void unpack(sfs::block &block) {
        if (!block.compressed) {
            require(block.bytes.size() <= transfer_block);
            return;
        }
        require(snappy);
        if (decoded_write.empty()) decoded_write.resize(transfer_block);
        auto size = decompress_payload(block.bytes, decoded_write);
        require(size != 0);
        block = {str_view(decoded_write).substr(0, size), false};
    }

    template<class M, auto F> reply invoke(input in) {
        auto request = in.read<M>();
        in.finish();
        if constexpr (requires { requires M::mutating; }) require(!service.tree.read_only, code::denied);
        if constexpr (std::same_as<M, msg::write>) unpack(request.data);
        using result = decltype((service.*F)(request));
        if constexpr (std::is_void_v<result>) {
            (service.*F)(request);
            return status();
        } else {
            return reply((service.*F)(request));
        }
    }

    template<class R, class Arg>
    static auto operand(R (sfs_session::*)(Arg)) -> std::remove_cvref_t<Arg>;

    template<auto... Methods>
    static consteval auto handlers() {
        arr<reply (rpc_server::*)(input), 256> table{};
        auto bind = [&]<auto Method>() {
            using M = decltype(operand(Method));
            auto &slot = table[u8(M::opcode)];
            if (slot) throw "duplicate shoreFS opcode";
            slot = &rpc_server::invoke<M, Method>;
        };
        (bind.template operator()<Methods>(), ...);
        return table;
    }

    // serve awaits session changes before reusing the packet or accessing fids again.
    // Only pinned reads and self-contained directory streams run independently.
    auto disk_executor() {
        if (!disk) disk.emplace(std::clamp<unsigned>(std::thread::hardware_concurrency(), 2, slots));
        return disk->get_executor();
    }

    task<reply> filesystem(sfs::op op, input in) {
        using S = sfs_session;
        static constexpr auto table = handlers<
            &S::walk, &S::write, &S::statfs, &S::getattr, &S::setattr, &S::readlink, &S::resolve,
            &S::fsync, &S::lock, &S::mkdir, &S::renameat, &S::unlinkat, &S::match>();

        auto handler = table[u8(op)];
        require(handler != nullptr);
        co_return (this->*handler)(in);
    }

    task<read_job> open(msg::openat request) {
        co_return service.openat(request);
    }

    task<reply_stream> list(msg::readdir request) {
        co_return service.readdir(request);
    }

    task<reply> clunk(sfs::fid handle) {
        service.fids.clunk(handle);
        co_return status();
    }

    task<std::pair<fio::dir, const selected_root *>> watch_directory(msg::watch request) {
        auto [base, path] = request;
        auto loc = service.fids.resolve(base, path);
        co_return std::pair{fio::open_dir(loc.base, loc.name), loc.scope};
    }

    task<reply> dispatch(sfs::op op, u32 id, input in) {
        if (op == sfs::op::watch) {
            require(bool(monitor), code::unsupported);
            require(streams.size() < watch_limit, code::failure);
            auto [dir, scope] = co_await capy::run(disk_executor())(
                watch_directory(in.decode<msg::watch>()));
            auto sub = std::make_shared<subscription>(monitor(std::move(dir)), scope);
            streams.emplace(id, sub);
            capy::run_async(link.context.get_executor(), stop.get_token(),
                [this, id, sub](std::exception_ptr error = {}) noexcept {
                    streams.erase(id);
                    if (error && !stop.stop_requested()) {
                        failure_reason = error;
                        stop.request_stop();
                    }
                    sub->done.set();
                })(publish(id, *sub));
            co_return reply(sfs::result::subscribed);
        }
        if (op == sfs::op::mounted) {
            require(link.announce(in.decode<msg::mounted>().point));
            co_return reply(sfs::result::extended);
        }
        co_return co_await capy::run(disk_executor())(filesystem(op, in));
    }

    std::stop_source stop;
    std::exception_ptr failure_reason;

    struct subscription {
        box<export_fs::directory_watch> source;
        std::stop_token revoked;
        std::stop_source cancel;
        capy::async_event acknowledged, done;

        subscription(box<export_fs::directory_watch> watch, const selected_root *root)
            : source(std::move(watch)), revoked(root->revoked.get_token()) {}
    };
    export_fs::watch_factory monitor;
    hash_map<u32, std::shared_ptr<subscription>> streams;

    task<void> publish(u32 tag, subscription &sub) {
        auto cancel = [&]() noexcept { sub.cancel.request_stop(); };
        std::stop_callback shutdown(stop.get_token(), cancel);
        std::stop_callback revoke(sub.revoked, cancel);
        auto [ec] = co_await sub.acknowledged.wait();
        if (ec) sub.cancel.request_stop();
        // Only cancel native waits. An in-flight frame must finish before END.
        for (;;) {
            bool reset;
            try {
                reset = co_await capy::run(sub.cancel.get_token())(sub.source->next());
            } catch (const std::system_error &) {
                break;
            }
            if (sub.cancel.stop_requested()) break;
            reply chunk(sfs::result::chunk);
            chunk.add(u8(reset));
            co_await link.write(chunk.frame(tag));
            if (sub.cancel.stop_requested()) break;
        }
        if (!stop.stop_requested()) {
            auto end = sub.cancel.stop_requested() ? reply(sfs::result::end) : status(code::failure);
            co_await link.write(end.frame(tag));
        }
    }

    task<void> flush(u32 oldtag) {
        auto it = streams.find(oldtag);
        if (it == streams.end()) co_return;
        auto sub = it->second;
        sub->cancel.request_stop();
        auto [ec] = co_await sub->done.wait();
        if (ec) throw std::system_error(ec);
    }

    // Charge a full block until the last byte is written. A slow peer bounds
    // both disk work and queued replies to one 2 MiB window.
    static constexpr usize slots = (2 << 20) / transfer_block;
    opt<capy::thread_pool> disk;

    capy::async_mutex bulk_writer;
    static_assert(slots > 0 && slots <= 32);
    static constexpr u32 full = ~u32{} >> (32 - slots);
    arr<str, slots> buffers{};
    u32 busy{}; // One bit per reply buffer, owned by the executor.
    capy::async_event progress;

    static task<reply> disk_frame(read_job &job, bool compress, str storage) {
        auto out = read_reply(job, compress, std::move(storage));
        job.file.reset();
        co_return out;
    }

    static task<reply> disk_frame(reply_stream &stream, bool, str storage) {
        auto out = respond([&] { return stream(std::move(storage)); });
        if (out.type() != u8(sfs::result::chunk)) stream = nullptr;
        co_return out;
    }

    template<class Job>
    task<void> bulk(Job job, str &buffer, u32 id, sfs::op code) {
        [[maybe_unused]] usize sent{};
        for (;;) {
            auto out = co_await capy::run(disk_executor())(disk_frame(job, snappy, std::move(buffer)));
            const bool more = out.type() == u8(sfs::result::chunk);
            // Let metadata replies pass between directory chunks and completed reads.
            auto [ec] = co_await bulk_writer.lock();
            if (ec) throw std::system_error(ec);
            std::lock_guard lock(bulk_writer, std::adopt_lock);
            co_await link.write(out.frame(id));
            sent += out.data.size();
            buffer = std::move(out.data);
            if (!more) break;
        }
        SSHO_PROBE(end, exporter, code, id, sent);
    }

    // Construct the task inside Capy's frame allocator scope.
    auto launch(u32 slot = 0) {
        busy |= slot;
        return capy::run_async(link.context.get_executor(), stop.get_token(),
            [this, slot](std::exception_ptr error = {}) noexcept {
                if (error && !stop.stop_requested()) failure_reason = error;
                if (!slot || error) stop.request_stop();
                if (slot) {
                    busy &= ~slot;
                    progress.set();
                }
            });
    }

    void submit(auto job, u32 id, sfs::op code) {
        const auto index = std::countr_one(busy);
        launch(u32{1} << index)(bulk(std::move(job), buffers[index], id, code));
    }

    task<void> drain(usize limit = 0) {
        while (usize(std::popcount(busy)) > limit) {
            progress.clear();
            auto [ec] = co_await progress.wait();
            if (ec) throw std::system_error(ec);
        }
    }

    u32 msize{};
    u8 features{};
    bool attached{};

    reply version(input in) {
        auto offer = in.decode<msg::version>();
        require(offer.revision == sfs::protocol && offer.msize >= 2 * transfer_block, code::unsupported);
        msize = std::min(sfs::max_frame, offer.msize);
        features = offer.features & 7;
        snappy = features & 2;
        reply out(sfs::result::negotiated);
        out.add(sfs::negotiated{sfs::protocol, msize, features});
        return out;
    }

    reply attach(input in, source mode) {
        auto [id, writable, name] = in.decode<msg::attach>();
        auto &tree = service.tree;
        require(writable <= 1 && tree.roots.size() < 256);
        service.fids.check_new(id);
        str home;
        selected_root root;
        if (mode == source::direct) {
            require(valid_mount_root(name) && (!attached || tree.read_only == !writable), code::denied);
            auto login = export_host::login_home();
            home = wire_path(login);
            try {
                root = select_root(name, login);
            } catch (const std::invalid_argument &) {
                throw failure{code::denied};
            }
            require(valid_resolved_root(home) && valid_resolved_root(root.name), code::denied);
            tree.read_only = !writable;
        } else {
            require(!attached && name.empty(), code::denied);
            root = std::move(*tree.local);
        }
        if (!attached) {
            service.leases = features & 4;
            if (features & 1) {
                try {
                    monitor = export_fs::monitor(link.context, stop.get_token());
                } catch (const std::system_error &) {
                    // Native watches are advisory. Metadata still has a TTL.
                }
            }
        }
        auto host = export_host::host_name();
        auto platform = root.platform ? str_view(root.platform) : str_view{};
        auto flags = u8((snappy ? 2 : 0) | (service.leases ? 4 : 0) | (monitor ? 1 : 0));
        auto identity = root.drives.empty() ? root.handle.stat().id : sfs_session::synthetic("/").id;
        reply out(sfs::result::attached);
        out.add(sfs::attached{identity, u8(!tree.read_only), flags, host, platform, home, root.name});
        root.name = mount_prefix(std::move(root.name), platform == "windows");
        tree.roots.emplace(id, std::move(root));
        attached = true;
        return out;
    }

    task<void> serve(source mode, bool managed) {
        if (managed) {
            co_await register_mount(link);
            launch()(supervise());
        }
        str packet;
        u32 size;
        while (co_await link.read(reinterpret_cast<char *>(&size), 4)) {
            size = byte_order<std::endian::big>(size);
            require(size >= sfs::routing_size && size <= (msize ? msize : sfs::max_frame));
            packet.resize(size);
            require(co_await link.read(packet.data(), size));
            input in{packet};
            auto op = in.number<u8>();
            auto id = in.number();
            require(id != 0 && !streams.contains(id));
            if (!msize || op == u8(sfs::op::attach)) {
                auto out = respond([&] {
                    if (msize) return attach(in, mode);
                    require(op == u8(sfs::op::version));
                    return version(in);
                });
                co_await link.write(out.frame(id));
                if (!msize || (!attached && op == u8(sfs::op::attach))) co_return;
                continue;
            }
            require(attached);
            SSHO_PROBE(begin, exporter, op, id, size + 4);
            const auto code = sfs::op(op);
            if (code == sfs::op::flush) {
                u32 oldtag{};
                auto ack = respond([&] {
                    oldtag = in.decode<msg::flush>().oldtag;
                    require(oldtag && oldtag != id);
                    return status();
                });
                if (oldtag && oldtag != id) co_await flush(oldtag);
                co_await link.write(ack.frame(id));
                SSHO_PROBE(end, exporter, op, id, ack.data.size());
                continue;
            }
            opt<reply> result;
            try {
                if (code == sfs::op::readdir) {
                    if (busy == full) co_await drain(slots - 1);
                    auto stream = co_await capy::run(disk_executor())(list(in.decode<msg::readdir>()));
                    submit(std::move(stream), id, code);
                    continue;
                }
                if (code == sfs::op::read || code == sfs::op::openat) {
                    auto job = code == sfs::op::read
                        ? service.read(in.decode<msg::read>())
                        : co_await capy::run(disk_executor())(open(in.decode<msg::openat>()));
                    job.range.count = std::min(job.range.count, transfer_block);
                    if (!job.opened || job.range.count) {
                        if (busy == full) co_await drain(slots - 1);
                        submit(std::move(job), id, code);
                        continue;
                    }
                    result = read_reply(job, snappy);
                } else if (code == sfs::op::clunk) {
                    const auto close = in.decode<msg::clunk>();
                    if (busy && service.tree.roots.contains(close.handle)) co_await drain();
                    result = co_await capy::run(disk_executor())(clunk(close.handle));
                } else {
                    result = co_await dispatch(code, id, in);
                }
            } catch (failure e) {
                result = status(e.code);
            } catch (const std::system_error &e) {
                if (stop.stop_requested()) throw;
                result = error_reply(e.code());
            }
            auto &out = *result;
            co_await link.write(out.frame(id));
            if (out.type() == u8(sfs::result::subscribed))
                streams.at(id)->acknowledged.set();
            SSHO_PROBE(end, exporter, op, id, out.data.size());
        }
        if (busy) co_await drain();
    }

    task<void> supervise() {
        export_link control(link.context, true);
        char byte;
        co_await control.read(&byte, 1);
    }

    int run(source mode = source::local, bool managed = false) {
        launch()(serve(mode, managed));
        link.context.run();
        if (failure_reason) std::rethrow_exception(failure_reason);
        return link.finish();
    }
};

task<void> register_mount(export_link &peer) {
    // The credential reader may already have buffered the registration on cin.
    // Only hand stdin to the asynchronous stop monitor after consuming it.
    str request(sizeof(u32), 0);
    if (!std::cin.read(request.data(), sizeof(u32)))
        throw std::runtime_error("Missing mount registration");
    const auto size = load_uint<u32>(request.data());
    if (!size || size > 8192) throw std::runtime_error("Invalid mount registration length");
    request.resize(sizeof(u32) + size);
    if (!std::cin.read(request.data() + sizeof(u32), size))
        throw std::runtime_error("Incomplete mount registration");

    arr<char, 5> greeting;
    if (!co_await peer.read(greeting.data(), greeting.size()) || greeting[0] != 1)
        throw std::runtime_error("Missing dial greeting");
    const auto length = load_uint<u32>(greeting.data() + 1);
    if (!length || length > 69632) throw std::runtime_error("Invalid dial greeting length");
    str body(length, 0);
    if (!co_await peer.read(body.data(), length)) throw std::runtime_error("Incomplete dial greeting");
    co_await peer.write(request);
}
} // namespace

int ssho::export_server::serve_export(csio::io_context &context, sfs_session &service,
                                       ssh_channel_stream *reverse, bool managed) {
    if (reverse) {
        export_link peer(context, *reverse);
        return rpc_server(peer, service).run(rpc_server::source::reverse, managed);
    }
    export_link stream(context);
    return rpc_server(stream, service).run(service.tree.local ? rpc_server::source::local
                                                             : rpc_server::source::direct);
}
