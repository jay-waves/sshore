#include <doctest/doctest.h>
#include "tunnel_pool.hpp"
#include "ebpf_tunnel.hpp"
#include <cstdlib>
#include <future>
#include <set>
#include <sys/wait.h>

using namespace ssho;

namespace {
struct registry {
    char dir[32] = "tunnel-pool-XXXXXX";
    registry() {
        if (!mkdtemp(dir))
            throw std::system_error(errno, std::generic_category());
    }
    ~registry() {
        std::filesystem::remove_all(dir);
    }
};
} // namespace

TEST_CASE("tunnel-pool: concurrent workers reserve distinct slots until release") {
    registry state;
    std::array<tunnel_pool, 8> workers;
    std::vector<std::future<u32>> claims;
    for (usize i = 0; i < workers.size(); ++i) {
        claims.push_back(std::async(std::launch::async, [&, i] {
            return workers[i].acquire(std::to_string(i), 1, 0, state.dir);
        }));
    }
    std::set<u32> slots;
    for (auto &claim : claims)
        CHECK(slots.insert(claim.get()).second);
    CHECK(slots.size() == workers.size());
}

TEST_CASE("tunnel-pool: reconnect keeps the pinned address and respects live leases") {
    registry state;
    constexpr u32 pinned = 42;
    tunnel_pool reconnect;
    {
        tunnel_pool tcp, udp;
        REQUIRE(tcp.acquire("peer", 1, pinned, state.dir) == pinned);
        CHECK_THROWS_AS(reconnect.acquire("peer", 2, pinned + 1, state.dir), std::runtime_error);
        CHECK_THROWS_AS(reconnect.acquire("other", 2, pinned, state.dir), std::runtime_error);
        REQUIRE(udp.acquire("peer", 2, 0, state.dir) == pinned);
        CHECK_THROWS_AS(reconnect.acquire("peer", 1, pinned, state.dir), std::runtime_error);
    }
    CHECK(reconnect.acquire("peer", 3, pinned, state.dir) == pinned);
}

TEST_CASE("tunnel-pool: failed claims release TCP and stale slots are reusable") {
    registry state;
    tunnel_pool udp, failed, tcp;
    const auto slot = udp.acquire("first", 2, 0, state.dir);
    REQUIRE_THROWS_AS(failed.acquire("first", 3, slot, state.dir), std::runtime_error);
    // The failed worker is still alive, but its partial TCP claim must be gone.
    REQUIRE(tcp.acquire("first", 1, 0, state.dir) == slot);
    const auto child = fork();
    REQUIRE(child >= 0);
    if (!child) {
        tunnel_pool worker;
        // Exit without destructors, leaving a stale registry entry.
        _exit(worker.acquire("second", 3, 0, state.dir) == slot + 1 ? 0 : 1);
    }
    int status{};
    REQUIRE(waitpid(child, &status, 0) == child);
    REQUIRE(WIFEXITED(status));
    REQUIRE(WEXITSTATUS(status) == 0);
    tunnel_pool reconnect;
    CHECK(reconnect.acquire("third", 3, slot + 1, state.dir) == slot + 1);
}

TEST_CASE("tunnel-udp: route lookup compares address bytes across receive batches") {
    ssho_udp_key key{{42, {127, 0, 0, 1}, {127, 0, 64, 1}, 443}, {127, 0, 0, 1}, 5000};
    auto next = key;
    CHECK(std::is_eq(key <=> next));
    ++next.peer[3];
    CHECK(key < next);
    next = key;
    ++next.binding.relay[3];
    CHECK(key < next);
}
