#include "sfs_client.hpp"
#include <doctest/doctest.h>

namespace {
using namespace ssho;

static_assert(sfs::wire_size(sfs::msg::read{}) == 20);
static_assert(sfs::wire_size(sfs::metadata{}) == 20);

TEST_CASE("shoreFS v4 rename matches the wire bytes and borrows names") {
    using namespace std::literals;
    constexpr auto wire = "\0\0\0\x11\x09\x01\x02\x03\x04\x01"
                          "\0\0\0\x01" "a" "\0\0\0\x02" "bc"sv;
    sfs::request request = sfs::msg::rename{1, "a", "bc"};
    auto frame = request.frame(0x01020304);
    CHECK(frame == wire);

    auto body = wire.substr(9);
    sfs::reader<sfs::invalid_reply> in{body};
    auto [replace, from, to] = in.decode<sfs::msg::rename>();
    CHECK(replace == 1);
    CHECK(from == "a");
    CHECK(to == "bc");
    CHECK(to.data() == body.data() + 10);
    for (usize n = 0; n < body.size(); ++n) {
        in.body = body.substr(0, n);
        CHECK_THROWS_AS(in.decode<sfs::msg::rename>(), std::runtime_error);
    }
    auto trailing = str(body) + 'x';
    in.body = trailing;
    CHECK_THROWS_AS(in.decode<sfs::msg::rename>(), std::runtime_error);
}

TEST_CASE("shoreFS v4 write preserves big-endian offsets and flagged binary data") {
    using namespace std::literals;
    constexpr auto wire = "\0\0\0\x1c\x06\0\0\0\x07"
                          "\0\0\0\0\0\0\0\x01\x01\x02\x03\x04\x05\x06\x07\x08"
                          "\x80\0\0\x03" "a\0b"sv;
    auto request = sfs::write_at(1, 0x0102030405060708ULL, "a\0b"sv, true);
    auto frame = request.frame(7);
    CHECK(frame == wire);
    sfs::reader<sfs::invalid_reply> in{wire.substr(9)};
    auto [handle, offset, data] = in.decode<sfs::msg::write>();
    CHECK(handle == 1);
    CHECK(offset == 0x0102030405060708ULL);
    CHECK(data.compressed);
    CHECK(data.bytes == "a\0b"sv);
}

TEST_CASE("shoreFS sparse updates encode only the selected target and fields") {
    using namespace std::literals;
    sfs::msg::setattr update_by_path{.path = "a", .flags = sfs::attr_mode, .mode = 0644};
    sfs::msg::setattr update_by_handle{.options = update::handle, .handle = 42,
        .flags = sfs::attr_size | sfs::attr_times, .size = 9, .atime = 1, .mtime = 2};
    str bytes;
    sfs::encode(bytes, update_by_path);
    CHECK(bytes == "\0\0\0\0\0\0\0\x01" "a" "\0\0\0\x04\0\0\x01\xa4"sv);
    CHECK(bytes.size() == sfs::wire_size(update_by_path));
    bytes.clear();
    sfs::encode(bytes, update_by_handle);
    CHECK(bytes.size() == 32);
    sfs::reader<sfs::invalid_reply> in{bytes};
    auto change = in.decode<sfs::msg::setattr>();
    CHECK(change.handle == 42);
    CHECK(change.path.empty());
    CHECK(change.size == 9);
    CHECK(change.mode == 0);
    CHECK(change.atime == 1);
    CHECK(change.mtime == 2);
}

TEST_CASE("shoreFS enables Snappy by default independently of watches") {
    auto features = [](sfs::request request) {
        auto frame = request.frame(sfs::version);
        return u8(frame.back());
    };
    CHECK(features(sfs::hello()) == 2);
    CHECK(features(sfs::hello({}, false, true, true)) == 6);
    CHECK(features(sfs::hello("root", true)) == 3);
    CHECK(features(sfs::hello({}, true, false)) == 1);
}

// Deliberately split both headers and bodies at byte boundaries.
struct fragmented {
    str input, output;
    usize pos{};
    bool canceled{};
    usize fail_after = str::npos;
    usize reply_after{};
    capy::async_waker written;

    void reply(sfs::result kind, u32 id, u32 length = 5) {
        char bytes[9];
        store_uint(bytes, length);
        bytes[4] = char(kind);
        store_uint(bytes + 5, id);
        input.append(bytes, sizeof bytes);
    }
    task<results<usize>> read_some(const auto &buffers) {
        if (output.size() < reply_after) {
            auto [ec] = co_await written.wait();
            if (ec) co_return {ec, 0};
        }
        capy::mutable_buffer buf(*capy::buffer_sequence_begin(buffers));
        if (pos == input.size()) co_return {std::make_error_code(std::errc::io_error), 0};
        *static_cast<char *>(buf.data()) = input[pos++];
        co_return {error_code{}, 1};
    }
    task<results<usize>> write_some(const auto &buffers) {
        capy::const_buffer buf(*capy::buffer_sequence_begin(buffers));
        if (output.size() == fail_after)
            co_return {std::make_error_code(std::errc::broken_pipe), 0};
        output.push_back(*static_cast<const char *>(buf.data()));
        if (output.size() == reply_after) written.wake();
        co_return {error_code{}, 1};
    }
    void cancel() { canceled = true; }
};

task<results<>> pipeline(fragmented &stream, vec<u32> &order) {
    sfs::client peer(stream, [&](str_view dir) {
        CHECK(dir == "/");
        order.push_back(42);
    });
    auto first = sfs::hello();
    auto [ec] = co_await peer.exchange({&first, 1}, [](u32, sfs::response) {});
    if (ec) co_return {ec};
    arr batch{sfs::read_at(1, 0, 1), sfs::read_at(1, 1, 1)};
    co_return co_await peer.exchange(batch, [&](u32 i, sfs::response r) {
        order.push_back(i);
        CHECK(r.string() == "x");
        r.finish();
    });
}

TEST_CASE("shoreFS matches fragmented replies by ID and stops on malformed streams") {
    csio::io_context context{1};
    fragmented stream;
    stream.reply(sfs::result::ready, sfs::version, 13);
    stream.input.append(8, '\0');
    auto data = [&](u32 id) {
        stream.reply(sfs::result::data, id, 10);
        stream.input.append("\0\0\0\1x", 5);
    };
    stream.reply(sfs::result(directory_change), 0, 10);
    stream.input.append("\0\0\0\1/", 5);
    data(sfs::version + 2);
    vec<u32> order;
    bool valid{};
    SUBCASE("reverse order") { data(sfs::version + 1); valid = true; }
    SUBCASE("noncanonical notification") {
        stream.reply(sfs::result(directory_change), 0, 12);
        stream.input.append("\0\0\0\3/..", 7);
    }
    SUBCASE("reserved ID") { data(0); }
    SUBCASE("duplicate") { data(sfs::version + 2); }
    SUBCASE("unknown ID") { data(sfs::version + 3); }
    SUBCASE("oversized") { stream.reply(sfs::result::data, sfs::version + 1, sfs::max_frame + 1); }
    SUBCASE("wrong operation") { stream.reply(sfs::result::end, sfs::version + 1); }
    SUBCASE("truncated body") { stream.reply(sfs::result::data, sfs::version + 1, 10); }
    if (valid) {
        CHECK(run(context, pipeline(stream, order)) == 0);
        CHECK(order == vec<u32>{42, 1, 0});
        CHECK(load_uint<u32>(stream.output.data()) == 10);
        CHECK_FALSE(stream.canceled);
    } else {
        CHECK(run(context, pipeline(stream, order)) != 0);
        CHECK(order == vec<u32>{42, 1});
        CHECK(stream.canceled);
    }
}

TEST_CASE("shoreFS hands off the reader across concurrent calls") {
    csio::io_context context{1};
    fragmented stream;
    sfs::client peer(stream);
    auto hello = sfs::hello();
    stream.reply(sfs::result::ready, sfs::version);
    REQUIRE(run(context, peer.exchange({&hello, 1}, [](u32, sfs::response) {})) == 0);

    // Force three independent flights before the first reply. Complete the
    // second flight, then the reader, leaving the third to take over.
    sfs::request space = sfs::msg::space{"/"};
    arr batch{space, space, space};
    stream.reply_after = stream.output.size() + 3 * batch.front().size();
    usize expected = 3;
    SUBCASE("handoff") {}
    SUBCASE("missing final reply") { expected = 2; }
    SUBCASE("reader fails while both siblings wait") { expected = 0; }
    if (expected) {
        stream.reply(sfs::result::status, sfs::version + 2);
        stream.reply(sfs::result::status, sfs::version + 1);
        if (expected == 3) stream.reply(sfs::result::status, sfs::version + 3);
    }
    usize replies{}, errors{};
    auto issue = [&](sfs::request &item) -> task<results<>> {
        auto [ec] = co_await peer.exchange({&item, 1}, [&](u32, sfs::response) { ++replies; });
        if (ec) ++errors;
        // Observe every completion without when_all canceling the other waiters.
        co_return {error_code{}};
    };
    auto requests = [&]() -> task<results<>> {
        auto [ec, a, b, c] = co_await capy::when_all(issue(batch[0]), issue(batch[1]), issue(batch[2]));
        co_return {ec};
    };
    CHECK(run(context, requests()) == 0);
    CHECK(replies == expected);
    CHECK(errors == 3 - expected);
    CHECK(stream.canceled == (expected != 3));
}

TEST_CASE("shoreFS routes interleaved streams until each end or error") {
    csio::io_context context{1};
    fragmented stream;
    sfs::client peer(stream);
    auto hello = sfs::hello();
    stream.reply(sfs::result::ready, sfs::version);
    REQUIRE(run(context, peer.exchange({&hello, 1}, [](u32, sfs::response) {})) == 0);
    arr requests{sfs::request(sfs::msg::list{"/a"}), sfs::request(sfs::msg::list{"/b"})};
    stream.reply(sfs::result::chunk, sfs::version + 1);
    stream.reply(sfs::result::chunk, sfs::version + 2);
    stream.reply(sfs::result::status, sfs::version + 2, 9);
    stream.input.append("\0\0\0\4", 4);
    stream.reply(sfs::result::end, sfs::version + 1);
    vec<u32> order;
    auto receive = [&](u32 index, sfs::response r) {
        order.push_back(index);
        if (r.kind == sfs::result::status) CHECK(r.number() == sfs::code::failure);
        r.finish();
    };
    CHECK(run(context, peer.exchange(requests, receive)) == 0);
    CHECK(order == vec<u32>{0, 1, 1, 0});
}

TEST_CASE("shoreFS aborts the session when a response consumer throws") {
    csio::io_context context{1};
    fragmented stream;
    sfs::client peer(stream);
    auto hello = sfs::hello();
    stream.reply(sfs::result::ready, sfs::version);
    auto reject = [](u32, sfs::response) { throw std::runtime_error("consumer failed"); };
    CHECK(run(context, peer.exchange({&hello, 1}, reject)) != 0);
    CHECK(stream.canceled);
    const auto sent = stream.output.size();
    sfs::request lookup = sfs::msg::lookup{u8(sfs::lookup::path), "/"};
    CHECK(run(context, peer.exchange({&lookup, 1}, [](u32, sfs::response) {})) != 0);
    CHECK(stream.output.size() == sent);
}

TEST_CASE("shoreFS never resumes a partially sent frame") {
    csio::io_context context{1};
    fragmented stream;
    sfs::client peer(stream);
    auto hello = sfs::hello();
    auto discard = [](u32, sfs::response) {};
    stream.reply(sfs::result::ready, sfs::version);
    REQUIRE(run(context, peer.exchange({&hello, 1}, discard)) == 0);
    stream.fail_after = stream.output.size() + 10;
    auto write = sfs::write_at(1, 0, "data");
    CHECK(run(context, peer.exchange({&write, 1}, discard)) != 0);
    CHECK(stream.canceled);
    stream.fail_after = str::npos;
    auto sent = stream.output.size();
    CHECK(run(context, peer.exchange({&write, 1}, discard)) != 0);
    CHECK(stream.output.size() == sent);
}

TEST_CASE("shoreFS rejects unsolicited changes without a listener") {
    csio::io_context context{1};
    fragmented stream;
    sfs::client peer(stream);
    auto discard = [](u32, sfs::response) {};
    auto hello = sfs::hello();
    stream.reply(sfs::result::ready, sfs::version);
    REQUIRE(run(context, peer.exchange({&hello, 1}, discard)) == 0);
    stream.reply(sfs::result(directory_change), 0, 9);
    stream.input.append(4, '\0');
    sfs::request lookup = sfs::msg::lookup{u8(sfs::lookup::path), "/"};
    CHECK(run(context, peer.exchange({&lookup, 1}, discard)) != 0);
    CHECK(stream.canceled);
}
} // namespace
