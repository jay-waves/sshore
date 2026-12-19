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

int main() {
    registry state;
    tunnel_pool udp, failed, tcp;
    const auto slot = udp.acquire("first", 2, 0, state.dir);
    try {
        failed.acquire("first", 3, slot, state.dir);
        return 1;
    } catch (const std::runtime_error &) {
        // Keep the failed worker alive. Its partial TCP claim must already be gone.
    }
    if (tcp.acquire("first", 1, 0, state.dir) != slot)
        return 2;
    const auto child = fork();
    if (child < 0)
        return 3;
    if (!child) {
        tunnel_pool worker;
        // Exit without destructors, leaving a stale registry entry.
        _exit(worker.acquire("second", 3, 0, state.dir) == slot + 1 ? 0 : 1);
    }
    int status{};
    if (waitpid(child, &status, 0) != child || !WIFEXITED(status) || WEXITSTATUS(status))
        return 4;
    tunnel_pool reconnect;
    return reconnect.acquire("third", 3, slot + 1, state.dir) == slot + 1 ? 0 : 5;
}
