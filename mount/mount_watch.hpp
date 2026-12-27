#pragma once
#include "mount_client.hpp"
#include <list>

namespace ssho {
struct mount_client::subscriptions {
    struct subscription {
        str name;
        steady_clock::time_point deadline;
        bool confirmed{};
    };
    // Front is the most recently used directory.
    std::list<subscription> dirs;
};

} // namespace ssho
