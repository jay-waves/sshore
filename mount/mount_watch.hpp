#pragma once
#include "mount_sftp.hpp"
#include <list>

namespace ssho {
struct sftp_mount::subscriptions {
    struct subscription {
        str name;
        bool pending{};
        std::chrono::steady_clock::time_point deadline;
        bool confirmed{};
    };
    // Front is the most recently used directory. Pending entries cannot be evicted.
    std::list<subscription> dirs;
    bool disabled{};
};

} // namespace ssho
