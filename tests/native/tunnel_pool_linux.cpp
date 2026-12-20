#include <doctest/doctest.h>
#include "tunnel_pool.hpp"
#include <cstdlib>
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
