#include "fs_rpc_client.hpp"
#include <doctest/doctest.h>

namespace {
using namespace ssho;

TEST_CASE("mount RPC enables Snappy by default independently of watches") {
    auto features = [](rpc::request request) {
        auto frame = request.frame(rpc::version);
        return static_cast<const unsigned char *>(frame.data())[frame.size() - 1];
    };
    CHECK(features(rpc::hello()) == 2);
    CHECK(features(rpc::hello({}, false, true, true)) == 6);
    CHECK(features(rpc::hello("root", true)) == 3);
    CHECK(features(rpc::hello({}, true, false)) == 1);
}

// Deliberately split both headers and bodies at byte boundaries.
struct fragmented {
    str input, output;
    usize pos{};
    bool canceled{};
    usize fail_after = str::npos;

    void reply(rpc::result kind, u32 id, u32 length = 5) {
        char bytes[9];
        store_uint(bytes, length);
        bytes[4] = char(kind);
        store_uint(bytes + 5, id);
        input.append(bytes, sizeof bytes);
    }
    task<results<usize>> read_some(const auto &buffers) {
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
        co_return {error_code{}, 1};
    }
    void cancel() { canceled = true; }
};

task<results<>> pipeline(fragmented &stream, vec<u32> &order) {
    rpc::client peer(stream, [&](str_view dir) {
        CHECK(dir == "/");
        order.push_back(42);
    });
    auto first = rpc::hello();
    auto [ec] = co_await peer.exchange({&first, 1}, [](u32, rpc::response) {});
    if (ec) co_return {ec};
    arr batch{rpc::read_at(1, 0, 1), rpc::read_at(1, 1, 1)};
    co_return co_await peer.exchange(batch, [&](u32 i, rpc::response r) {
        order.push_back(i);
        CHECK(r.string() == "x");
        r.finish();
    });
}

TEST_CASE("mount RPC matches fragmented replies by ID and stops on malformed streams") {
    csio::io_context context{1};
    fragmented stream;
    stream.reply(rpc::result::ready, rpc::version, 13);
    stream.input.append(8, '\0');
    auto data = [&](u32 id) {
        stream.reply(rpc::result::data, id, 10);
        stream.input.append("\0\0\0\1x", 5);
    };
    stream.reply(rpc::result(directory_change), 0, 10);
    stream.input.append("\0\0\0\1/", 5);
    data(rpc::version + 2);
    vec<u32> order;
    bool valid{};
    SUBCASE("reverse order") { data(rpc::version + 1); valid = true; }
    SUBCASE("noncanonical notification") {
        stream.reply(rpc::result(directory_change), 0, 12);
        stream.input.append("\0\0\0\3/..", 7);
    }
    SUBCASE("reserved ID") { data(0); }
    SUBCASE("duplicate") { data(rpc::version + 2); }
    SUBCASE("unknown ID") { data(rpc::version + 3); }
    SUBCASE("oversized") { stream.reply(rpc::result::data, rpc::version + 1, rpc::max_frame + 1); }
    SUBCASE("wrong operation") { stream.reply(rpc::result::last, rpc::version + 1); }
    SUBCASE("truncated body") { stream.reply(rpc::result::data, rpc::version + 1, 10); }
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

TEST_CASE("mount RPC never resumes a partially sent frame") {
    csio::io_context context{1};
    fragmented stream;
    rpc::client peer(stream);
    auto hello = rpc::hello();
    auto discard = [](u32, rpc::response) {};
    stream.reply(rpc::result::ready, rpc::version);
    REQUIRE(run(context, peer.exchange({&hello, 1}, discard)) == 0);
    stream.fail_after = stream.output.size() + 10;
    auto write = rpc::write_at(1, 0, "data");
    CHECK(run(context, peer.exchange({&write, 1}, discard)) != 0);
    CHECK(stream.canceled);
    stream.fail_after = str::npos;
    auto sent = stream.output.size();
    CHECK(run(context, peer.exchange({&write, 1}, discard)) != 0);
    CHECK(stream.output.size() == sent);
}

TEST_CASE("mount RPC rejects unsolicited changes without a listener") {
    csio::io_context context{1};
    fragmented stream;
    rpc::client peer(stream);
    auto discard = [](u32, rpc::response) {};
    auto hello = rpc::hello();
    stream.reply(rpc::result::ready, rpc::version);
    REQUIRE(run(context, peer.exchange({&hello, 1}, discard)) == 0);
    stream.reply(rpc::result(directory_change), 0, 9);
    stream.input.append(4, '\0');
    auto lookup = rpc::lookup_request(rpc::lookup::path, "/");
    CHECK(run(context, peer.exchange({&lookup, 1}, discard)) != 0);
    CHECK(stream.canceled);
}
} // namespace
