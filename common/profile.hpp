#pragma once

#include <chrono>

namespace ssho {
class worker_profile {
    const char *worker;
    std::chrono::steady_clock::time_point start;

public:
    explicit worker_profile(const char *name);
    ~worker_profile();
};
} // namespace ssho
