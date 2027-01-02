#include <doctest/doctest.h>
#include "mount_cache.hpp"

using namespace ssho;

TEST_CASE("mount-cache: writable streams never replay delivered data") {
    read_cache<int> cache;
    cache.observe(1, 0, 4096);
    char out[2]{};
    CHECK_FALSE(cache.copy(1, 0, out));
    auto bytes = cache.take_buffer(8192);
    bytes[4096] = 'x';
    cache.publish(2, 4096, std::move(bytes), 4096);
    CHECK_FALSE(cache.copy(2, 4096, out));
    CHECK_FALSE(cache.copy(2, 8193, out));
    REQUIRE(cache.copy(2, 8192, out));
    CHECK(out[0] == 'x');
    CHECK_FALSE(cache.copy(2, 8192, out));
    cache.clear();
    CHECK_FALSE(cache.copy(2, 8194, out));
    CHECK(cache.read_size(1, 4096, 4096) == 4096);
}

TEST_CASE("mount-cache: accelerate only fully consumed writable prefetches") {
    read_cache<int> cache;
    cache.observe(1, 0, 4096);
    CHECK(cache.read_size(1, 4096, 4096) == 8192);
    cache.publish(1, 4096, cache.take_buffer(8192), 4096,
                  steady_clock::now() + std::chrono::seconds(1));
    CHECK(cache.read_size(1, 8192, 4096) == 8192);
    std::string page(4096, 0);
    REQUIRE(cache.copy(1, 8192, page));
    CHECK(cache.read_size(1, 12288, 4096) == 32768);
}

TEST_CASE("mount-cache: grow only adjacent reads on a live handle") {
    read_cache<int> cache;
    std::string data(128 * 1024, 'a');
    CHECK(cache.read_size(1, 0, 4096) == 4096);
    cache.remember(1, 0, {data.data(), 4096});
    CHECK(cache.read_size(1, 4096, 4096) == 8192);
    CHECK(cache.read_size(2, 4096, 4096) == 4096);
    CHECK(cache.read_size(1, 8192, 4096) == 4096);
    CHECK(cache.read_size(1, 4096, 262144) == 262144);
    auto buffer = cache.take_buffer(data.size());
    buffer.back() = 'z';
    char last{};
    CHECK_FALSE(cache.copy(1, 4095 + data.size(), {&last, 1}));
    cache.publish(1, 4096, std::move(buffer));
    REQUIRE(cache.copy(1, 4095 + data.size(), {&last, 1}));
    CHECK(last == 'z');
    CHECK(cache.read_size(1, 4096 + data.size(), 4096) == transfer_block);
    cache.forget(1);
    CHECK(cache.read_size(1, 4096, 4096) == 4096);
}

TEST_CASE("mount-cache: reads must fit a live window on the same handle") {
    read_cache<const void *> cache;
    std::string block(4096, 'a');
    block.back() = 'z';
    char out[2]{};
    cache.remember(&block, 10, block);
    REQUIRE(cache.copy(&block, 10 + block.size() - 2, out));
    CHECK(std::string_view(out, 2) == "az");
    CHECK_FALSE(cache.copy(&block, 9, out));
    CHECK_FALSE(cache.copy(&block, 10 + block.size() - 1, out));
    CHECK_FALSE(cache.copy(&cache, 10, out));
    cache.forget(&block);
    CHECK_FALSE(cache.copy(&block, 10, out));
}

TEST_CASE("mount-cache: writable path hits require the same generation and an unexpired lease") {
    metadata_cache cache;
    const auto now = std::chrono::steady_clock::now();
    cache.remember("/parent", attrs{}, now, 0);
    CHECK(cache.find("/parent", now, 0));
    CHECK_FALSE(cache.find("/parent", now, 1));
    CHECK_FALSE(cache.find("/parent", now + read_lease, 0));
}

TEST_CASE("mount-cache: invalidation respects subtree boundaries") {
    metadata_cache cache;
    auto snapshot = std::make_shared<listing>();
    cache.remember_list("/", snapshot);
    cache.remember("/src2/file", attrs{});
    cache.remember_list("/src2", snapshot);
    cache.remember("/src/tree/deep/file", attrs{});
    cache.remember("/dst/tree/deep/file", std::nullopt);
    cache.remember_list("/src/tree/deep", snapshot);
    cache.remember_list("/dst/tree", snapshot);

    // Moving tree between parents produces two directory notifications.
    cache.invalidate("/src");
    REQUIRE_FALSE(cache.find("/src/tree/deep/file"));
    REQUIRE_FALSE(cache.list("/src/tree/deep"));
    REQUIRE_FALSE(cache.list("/"));
    REQUIRE(cache.find("/dst/tree/deep/file"));
    cache.invalidate("/dst");
    REQUIRE_FALSE(cache.find("/dst/tree/deep/file"));
    REQUIRE_FALSE(cache.list("/dst/tree"));
    REQUIRE(cache.find("/src2/file"));
    REQUIRE(cache.list("/src2"));
    cache.invalidate("/");
    REQUIRE_FALSE(cache.find("/src2/file"));
    REQUIRE_FALSE(cache.list("/src2"));
    cache.remember("/root", attrs{});
    cache.invalidate({});
    CHECK_FALSE(cache.find("/root"));
}

TEST_CASE("mount-cache: LRU eviction and metadata expiry") {
    using namespace std::chrono_literals;
    metadata_cache cache;
    const auto now = std::chrono::steady_clock::now();
    for (size_t i = 0; i < metadata_cache::capacity; ++i)
        cache.remember(std::to_string(i), attrs{i, 0, false}, now);
    REQUIRE(cache.find("0", now));
    cache.remember("missing", {}, now);
    REQUIRE_FALSE(cache.find("1", now));
    REQUIRE(cache.find("0", now));
    REQUIRE(cache.find("2", now));
    cache.remember("missing", attrs{7, 0, false}, now + 500ms);
    const auto *updated = cache.find("missing", now + 1s);
    REQUIRE(updated);
    REQUIRE(*updated);
    REQUIRE((**updated).filesize == 7);
    REQUIRE_FALSE(cache.find("0", now + 1s));
}

TEST_CASE("mount-cache: directory budget and expiry") {
    using namespace std::chrono_literals;
    const auto now = std::chrono::steady_clock::now();
    metadata_cache directories;
    auto large = std::make_shared<listing>(metadata_cache::entry_limit);
    directories.remember_list("/", large, now);
    REQUIRE(directories.list("/", now + 4s) == large);
    directories.remember_list("/next", std::make_shared<listing>(1), now + 4s);
    REQUIRE_FALSE(directories.list("/", now + 4s));
    REQUIRE(directories.list("/next", now + 4s));
    REQUIRE_FALSE(directories.list("/next", now + 9s));
    directories.remember_list("/", std::make_shared<listing>(metadata_cache::entry_limit + 1), now);
    REQUIRE_FALSE(directories.list("/", now));
}

TEST_CASE("mount-cache: speculative listings yield to foreground listings") {
    metadata_cache cache;
    auto now = std::chrono::steady_clock::now();
    auto listing1 = std::make_shared<listing>(1);
    cache.remember_list("/", listing1, now);
    cache.remember_list("/child", listing1, now, true);
    cache.invalidate("/child", false);
    REQUIRE(cache.list("/", now));
    REQUIRE_FALSE(cache.list("/child", now));
    cache.remember_list("/child", listing1, now, true);
    cache.remember_list("/other", std::make_shared<listing>(metadata_cache::entry_limit - 1), now);
    CHECK_FALSE(cache.list("/child", now));
    CHECK(cache.list("/", now));
    CHECK(cache.list("/other", now));
}

TEST_CASE("mount-cache: qid paths are scoped to an attachment") {
    metadata_cache cache;
    const auto now = steady_clock::now();
    auto entries = std::make_shared<listing>();
    cache.remember_list("/dir", entries, now, false, {1, 0});
    REQUIRE(cache.list("/dir", now, true, {1, 0}) == entries);
    REQUIRE_FALSE(cache.list("/dir", now, true, {2, 0}));
}
