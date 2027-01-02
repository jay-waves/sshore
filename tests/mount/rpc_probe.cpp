#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include "sfs_client.hpp"
#include "stdio_stream.hpp"
#include <iostream>

namespace ssho {
namespace {
using namespace sfs;

void check(bool ok) {
    if (!ok) throw std::runtime_error("unexpected filesystem RPC reply");
}

void status(response r, u32 expected = 0) {
    check(r.kind == sfs::result::status && r.number() == expected);
    r.finish();
}

// Deliberately invalid v4 packets exercise server dispatch independently of
// the normal request builders. A rejected CLUNK must leave the handle live.
struct trailing_clunk {
    static constexpr auto opcode = op::clunk;
    u64 handle;
    u8 extra;
};
struct unknown_request {
    static constexpr auto opcode = op(239);
    u8 extra;
};

task<results<>> exercise(stdio_stream &stream, bool readonly) {
    client peer(stream);
    // This probe parses raw DATA strings without a Snappy decoder.
    constexpr fid root = 90;
    arr start{negotiate(readonly, false), request(msg::attach{root, 0, {}})};
    auto [init] = co_await peer.exchange(start, [&](u32 index, response r) {
        if (!index) {
            auto v = r.decode<negotiated>();
            check(v.revision == protocol && v.msize == max_frame);
        } else {
            auto a = r.decode<attached>();
            check(a.writable == !readonly && a.features == u8(readonly) && a.id.type == 0x80);
        }
    });
    if (init) co_return {init};

    arr queries{request(msg::statfs{root}), request(msg::match{root, "missing", "bad"})};
    auto [queried] = co_await peer.exchange(queries, [](u32 i, response r) {
        if (i) return status(r, 5);
        check(r.kind == sfs::result::extended && r.number<u64>() > 0);
        for (int j = 1; j < 11; ++j) r.number<u64>();
        r.finish();
    });
    if (queried) co_return {queried};

    if (readonly) {
        request watch = msg::watch{root, "/"};
        bool ended{};
        auto [subscribed] = co_await peer.exchange({&watch, 1}, [&](u32, response r) {
            check(r.kind == result::subscribed);
            r.finish();
            peer.retain(watch.tag(), [&](response part) {
                check(part.kind == result::end);
                part.finish();
                ended = true;
            });
        });
        if (subscribed) co_return {subscribed};
        // The old tag must be drained before Rflush. A second flush is harmless.
        arr flushes{request(msg::flush{watch.tag()}), request(msg::flush{watch.tag()})};
        auto [flushed] = co_await peer.exchange(flushes, [&](u32, response r) {
            check(ended);
            status(r);
        });
        if (flushed) co_return {flushed};

        vec<request> denied;
        denied.push_back(write_at(0, 0, "x"));
        denied.emplace_back(msg::fsync{0});
        denied.emplace_back(msg::mkdir{root, "sub"});
        denied.emplace_back(msg::setattr{.base = root, .path = "file", .flags = attr_size});
        denied.emplace_back(msg::renameat{root, "file", root, "renamed", 0});
        denied.emplace_back(msg::unlinkat{root, "file", 0});
        denied.emplace_back(msg::openat{root, 42, sfs::write | sfs::truncate, 0644, "file"});
        denied.emplace_back(msg::openat{root, 42, sfs::write | sfs::truncate, 0644, "missing"});
        auto [ec] = co_await peer.exchange(denied, [](u32, response r) { status(r, code::denied); });
        if (ec) co_return {ec};
    }
    constexpr fid handle = 42;
    request open = msg::openat{root, 42, sfs::read | sfs::write | create | exclusive, 0644, "file"};
    auto [opened] = co_await peer.exchange({&open, 1}, [&](u32, response r) {
        if (readonly) return status(r, 3);
        check(r.kind == sfs::result::attrs);
        check(r.attributes().size == 0);
        r.finish();
    });
    if (opened || readonly) co_return {opened};

    arr invalid{
        request(msg::walk{root, 0, "."}),
        request(msg::walk{root, handle, "."}),
        request(msg::openat{root, handle, sfs::write | sfs::truncate, 0644, "file"}),
        request(trailing_clunk{handle, 1}),
        request(unknown_request{0}),
        request(msg::renameat{root, "file", root, "renamed", 2}),
        request(msg::getattr{root, "file", 255})
    };
    auto [rejected] = co_await peer.exchange(invalid, [](u32, response r) { status(r, code::malformed); });
    if (rejected) co_return {rejected};

    // Cross the exporter's 2 MiB admission window.
    constexpr u32 blocks = 12;
    vec<request> batch;
    for (u32 i = 0; i < blocks; ++i)
        batch.push_back(write_at(handle, i * transfer_block, str(transfer_block, char(i)), false, i + 1 == blocks));
    batch.emplace_back(msg::fsync{handle});
    batch.emplace_back(msg::renameat{root, "file", root, "moved", 0});
    auto [written] = co_await peer.exchange(batch, [](u32 i, response r) {
        if (i + 1 != blocks) return status(r);
        check(r.kind == result::attrs && r.attributes().size == blocks * transfer_block);
        r.finish();
    });
    if (written) co_return {written};

    batch.clear();
    for (u32 i = 0; i < blocks; ++i)
        batch.push_back(read_at(handle, i * transfer_block, transfer_block));
    batch.emplace_back(msg::getattr{handle});
    // Insert a fresh binding while the disk pool still borrows the original.
    batch.emplace_back(msg::openat{root, 99, sfs::read, 0, "moved"});
    batch.emplace_back(msg::clunk{99});
    auto [read_error] = co_await peer.exchange(batch, [](u32 index, response r) {
        if (index < blocks) {
            check(r.kind == sfs::result::data && r.string() == str(transfer_block, char(index)));
            if (index == blocks - 1) check(r.number<u8>() == 1);
        } else if (index == blocks || index == blocks + 1) {
            check(r.kind == sfs::result::attrs && r.attributes().size == blocks * transfer_block);
        } else return status(r);
        r.finish();
    });
    if (read_error) co_return {read_error};

    // A pin keeps the object alive, but does not freeze its contents during truncation.
    arr truncate{request(msg::setattr{.base = handle, .flags = attr_size, .size = 37}),
                 request(msg::clunk{handle}), request(msg::getattr{root, "moved"})};
    auto [resized] = co_await peer.exchange(truncate, [](u32 i, response r) {
        if (i == 1) return status(r);
        check(r.kind == result::attrs && r.attributes().size == 37);
        r.finish();
    });
    if (resized) co_return {resized};

    // Walked objects survive rename. A second open relative to a directory
    // gets its own rights. Clunk only retires the named reference.
    batch.clear();
    batch.emplace_back(msg::mkdir{root, "sub"});
    batch.emplace_back(msg::walk{root, 1, "sub"});
    batch.emplace_back(msg::renameat{root, "sub", root, "renamed", 0});
    batch.emplace_back(msg::openat{1, 2, sfs::write | create, 0644, "child"});
    batch.emplace_back(msg::walk{1, 3, "child"});
    batch.emplace_back(msg::walk{root, 4, "renamed/child"});
    batch.emplace_back(msg::walk{1, 5, "../moved"});
    batch.emplace_back(msg::walk{1, 6, "/moved"});
    batch.push_back(read_at(3, 0, 1));
    batch.emplace_back(msg::walk{3, 6, {}});
    batch.emplace_back(msg::walk{root, 7, "renamed/missing"});
    batch.emplace_back(msg::getattr{7});
    batch.emplace_back(msg::clunk{1});
    batch.push_back(write_at(2, 0, "x"));
    batch.emplace_back(msg::getattr{3});
    batch.emplace_back(msg::getattr{1});
    batch.emplace_back(msg::openat{6, 7, sfs::read | sfs::write, 0, {}});
    batch.emplace_back(msg::lock{2, u8(lock_type::exclusive), 0, 1});
    batch.emplace_back(msg::lock{7, u8(lock_type::shared), 0, 1});
    batch.emplace_back(msg::lock{2, u8(lock_type::unlock), 0, 1});
    batch.emplace_back(msg::lock{7, u8(lock_type::shared), 0, 1});
    for (fid id : {2, 3, 4, 5, 6, 7}) batch.emplace_back(msg::clunk{id});
    batch.emplace_back(msg::unlinkat{root, "renamed/child", 0});
    batch.emplace_back(msg::unlinkat{root, "renamed", 1});
    u64 child{};
    auto [walked] = co_await peer.exchange(batch, [&](u32 i, response r) {
        if (i == 0) { check(r.attributes().id.type == 0x80); return r.finish(); }
        if (i == 7 || i == 8) return status(r, code::denied);
        if (i == 11 || i == 15) return status(r, code::failure);
        if (i >= 17 && i <= 20) {
            check(r.kind == result::locked && r.number<u8>() == u8(i == 18));
        } else if (i == 1 || (i >= 4 && i <= 6) || i == 9 || i == 10) {
            check(r.kind == result::walked);
            auto n = r.number();
            check(n == (i == 9 ? 0u : i == 5 || i == 6 ? 2u : 1u));
            qid last{};
            for (u32 k = 0; k < n; ++k) last = r.read<qid>();
            if (i != 10) {
                auto info = r.attributes();
                if (n) check(last == info.id);
                if (i == 4 || i == 5 || i == 9) check(info.id.path == child);
            }
        } else if (i == 3 || i == 14 || i == 16) {
            check(r.kind == result::attrs);
            auto info = r.attributes();
            if (i == 3) child = info.id.path;
            else check(info.size == 1 && info.id.path == child);
        } else return status(r);
        r.finish();
    });
    if (walked) co_return {walked};

    bool found{};
    unsigned pages{}, entries{};
    request list = msg::readdir{root, "/"};
    auto [listed] = co_await peer.exchange({&list, 1}, [&](u32, response r) {
        check(r.kind == sfs::result::chunk || r.kind == sfs::result::end);
        ++pages;
        for (auto n = r.number(); n; --n) {
            ++entries;
            auto name = r.string();
            auto attrs = r.attributes();
            if (name == "moved") {
                check(!found && attrs.size == 37);
                found = true;
            }
        }
        r.finish();
    });
    if (listed) co_return {listed};
    check(found && pages > 1 && entries == 2049);

    request append_open = msg::openat{root, 42, sfs::write | sfs::append, 0644, "moved"};
    auto [reopened] = co_await peer.exchange({&append_open, 1}, [&](u32, response r) {
        check(r.kind == sfs::result::attrs);
        check(r.attributes().size == 37);
        r.finish();
    });
    if (reopened) co_return {reopened};
    batch.clear();
    batch.push_back(write_at(handle, 0, "x"));
    batch.emplace_back(msg::setattr{.base = handle, .options = update::shrink_only,
                                    .flags = attr_size, .size = 100});
    batch.push_back(read_at(handle, 0, 1));
    batch.emplace_back(msg::clunk{handle});
    auto [appended] = co_await peer.exchange(batch, [](u32 i, response r) {
        if (i == 2) return status(r, code::denied);
        if (i != 1) return status(r);
        check(r.kind == sfs::result::attrs && r.attributes().size == 38);
        r.finish();
    });
    if (appended) co_return {appended};
    batch.clear();
    batch.emplace_back(msg::renameat{root, "moved", root, "../outside", 0});
    batch.emplace_back(msg::unlinkat{root, "moved", 0});
    batch.emplace_back(msg::getattr{root, "../outside"});
    batch.emplace_back(msg::openat{sfs::root_fid, 50, sfs::read, 0, "/../outside"});
    co_return co_await peer.exchange(batch, [](u32 i, response r) {
        status(r, i == 1 ? code::ok : code::denied);
    });
}
} // namespace

int probe_rpc(bool readonly) {
    csio::io_context context{1};
    stdio_stream stream(context);
    return run(context, exercise(stream, readonly));
}
} // namespace ssho
