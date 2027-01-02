#include <doctest/doctest.h>
#include "mount_cache.hpp"

using namespace ssho;

TEST_CASE("mount-cache: streams never replay delivered data") {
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

TEST_CASE("mount-cache: only a confirmed EOF permits a short cached read") {
    mount_cache cache;
    const auto expiry = steady_clock::now() + std::chrono::seconds(1);
    char out[64]{};
    cache.reads.publish(1, 0, {'a', 'b'}, 0, expiry);
    CHECK_FALSE(cache.reads.copy(1, 0, out));
    cache.reads.publish(1, 0, {'a', 'b'}, 0, expiry, {}, true);
    CHECK(cache.reads.copy(1, 0, out) == 2);
    CHECK(str_view(out, 2) == "ab");
    CHECK(cache.reads.copy(1, 2, out) == 0);
    CHECK_FALSE(cache.reads.copy(1, 0, out));
    cache.invalidate_reads();
    CHECK_FALSE(cache.reads.copy(1, 2, out));
    cache.reads.publish(2, 0, {}, 0, expiry, {}, true);
    CHECK(cache.reads.copy(2, 0, out) == 0);
}

TEST_CASE("mount-cache: accelerate only fully consumed prefetches") {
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
    cache.observe(1, 0, 4096);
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
    cache.publish(&block, 10, vec<char>(block.begin(), block.end()));
    REQUIRE(cache.copy(&block, 10 + block.size() - 2, out));
    CHECK(std::string_view(out, 2) == "az");
    CHECK_FALSE(cache.copy(&block, 9, out));
    CHECK_FALSE(cache.copy(&block, 10 + block.size() - 1, out));
    CHECK_FALSE(cache.copy(&cache, 10, out));
    cache.forget(&block);
    CHECK_FALSE(cache.copy(&block, 10, out));
}

namespace {
constexpr inode_key root{1, 1};
attrs object_info(u64 id, u64 size = 0) {
    return attrs{.filesize = size, .id = {.path = id}};
}
auto indexed(directory_snapshot items, u64 epoch = 0, steady_clock::time_point now = steady_clock::now()) {
    return std::make_unique<mount_cache::directory_index>(std::move(items), now, epoch);
}
} // namespace

TEST_CASE("mount-cache: WALK binds components without inventing attributes") {
    mount_cache cache;
    arr steps{qid{.path = 2}, qid{.path = 3}, qid{.path = 4}};
    cache.walk({root, "a/b/file"}, steps);
    CHECK(cache.resolve({root, "a/b"}) == inode_key{1, 3});
    attrs info{};
    CHECK_FALSE(cache.stat({root, "a/b"}, info));
    cache.remember({1, 4}, object_info(4, 7));
    REQUIRE(cache.stat({root, "a/b/file"}, info) == 0);
    CHECK(info.filesize == 7);
    CHECK_FALSE(cache.resolve({{2, 1}, "a/b/file"}));
    cache.bind({root, "missing"}, {});
    CHECK(cache.stat({root, "missing"}, info) == -ENOENT);
}

TEST_CASE("mount-cache: moving a directory preserves descendants and isolates the reused name") {
    mount_cache cache;
    cache.bind({root, "dir"}, 41);
    auto entries = std::make_shared<listing>();
    entries->push_back({"child", object_info(43, 7)});
    cache.remember_list({1, 41}, indexed(entries));
    attrs info{};
    REQUIRE(cache.stat({root, "dir/child"}, info) == 0);
    cache.changed();
    cache.forget({root, "dir"});
    cache.bind({root, "moved"}, 41);
    cache.bind({root, "dir"}, 42);
    cache.remember_list({1, 41}, indexed(entries, cache.generation));
    CHECK(cache.stat({root, "moved/child"}, info) == 0);
    CHECK_FALSE(cache.stat({root, "dir/child"}, info));
    CHECK(cache.list({1, 41}, steady_clock::now()) == entries);
    CHECK_FALSE(cache.list({2, 41}, steady_clock::now()));
}

TEST_CASE("mount-cache: hard links share attributes and writes retire only matching read windows") {
    mount_cache cache;
    const inode_key file{1, 0};
    cache.publish({root, "one"}, object_info(0, 7));
    cache.publish({root, "two"}, object_info(0, 9));
    cache.publish({root, "other"}, object_info(8, 5));
    attrs info{};
    REQUIRE(cache.stat({root, "one"}, info) == 0);
    CHECK(info.filesize == 9);
    const auto expiry = steady_clock::now() + std::chrono::seconds(1);
    cache.reads.publish(10, 0, {'a'}, 0, expiry, file);
    cache.reads.publish(11, 0, {'b'}, 0, expiry, file);
    cache.reads.publish(12, 0, {'c'}, 0, expiry, {2, 0});
    cache.modified(file);
    char out[1]{};
    CHECK_FALSE(cache.reads.copy(10, 0, out));
    CHECK_FALSE(cache.reads.copy(11, 0, out));
    CHECK(cache.reads.copy(12, 0, out) == 1);
    CHECK_FALSE(cache.stat({root, "two"}, info));
    CHECK(cache.stat({root, "other"}, info) == 0);
    cache.remember(file, object_info(0, 11));
    cache.forget({root, "two"});
    REQUIRE(cache.stat({root, "one"}, info) == 0);
    CHECK(info.filesize == 11);
    CHECK_FALSE(cache.stat({root, "two"}, info));
}

TEST_CASE("mount-cache: WATCH invalidates a parent and prevents stale listing publication") {
    mount_cache cache;
    cache.bind({root, "dir"}, 3);
    cache.publish({root, "dir/item"}, object_info(7));
    cache.publish({root, "sibling"}, object_info(8));
    auto pending = indexed(std::make_shared<listing>());
    cache.notified({root, "dir"});
    cache.remember_list({1, 3}, std::move(pending));
    CHECK_FALSE(cache.list({1, 3}, steady_clock::now()));
    CHECK_FALSE(cache.resolve({root, "dir/item"}));
    CHECK(cache.resolve({root, "sibling"}) == inode_key{1, 8});
    cache.invalidate();
    CHECK_FALSE(cache.resolve({root, "sibling"}));
}

TEST_CASE("mount-cache: LRU bounds objects and attribute expiry is independent of names") {
    mount_cache cache;
    const auto now = steady_clock::now();
    for (u64 i = 1; i <= mount_cache::capacity; ++i) cache.remember({1, i}, object_info(i), now);
    REQUIRE(cache.attributes(root, now));
    cache.remember({2, 1}, object_info(1), now);
    CHECK_FALSE(cache.attributes({1, 2}, now));
    CHECK(cache.attributes(root, now));
    CHECK_FALSE(cache.attributes(root, now + read_lease, true));
    cache.bind({root, "late"}, 7, now + read_lease);
    CHECK_FALSE(cache.attributes(root, now + mount_cache::lifetime));
    CHECK(cache.resolve({root, "late"}, now + mount_cache::lifetime) == inode_key{1, 7});
}

TEST_CASE("mount-cache: speculative lists yield to foreground entries and obey expiry") {
    mount_cache cache;
    const auto now = steady_clock::now();
    auto items = std::make_shared<listing>(1);
    cache.remember_list(root, indexed(items, 0, now));
    cache.remember_list({1, 2}, indexed(items, 0, now), true);
    auto large = std::make_shared<listing>(mount_cache::entry_limit - 1);
    cache.remember_list({1, 3}, indexed(large, 0, now));
    CHECK_FALSE(cache.list({1, 2}, now));
    CHECK(cache.list(root, now) == items);
    CHECK_FALSE(cache.list(root, now + mount_cache::lifetime));
    cache.remember_list(root, indexed(std::make_shared<listing>(mount_cache::entry_limit + 1)));
    CHECK_FALSE(cache.list(root, now));
}
