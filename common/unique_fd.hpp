#pragma once

#include <unistd.h>
#include <utility>

namespace ssho {
struct unique_fd {
    int value{-1};
    unique_fd() = default;
    explicit unique_fd(int v) : value(v) {}
    unique_fd(const unique_fd &) = delete;
    unique_fd &operator=(const unique_fd &) = delete;
    unique_fd(unique_fd &&o) noexcept : value(std::exchange(o.value, -1)) {}
    unique_fd &operator=(unique_fd &&o) noexcept {
        if (this != &o) {
            if (value >= 0) ::close(value);
            value = std::exchange(o.value, -1);
        }
        return *this;
    }
    ~unique_fd() { if (value >= 0) ::close(value); }
    int get() const noexcept { return value; }
    explicit operator bool() const noexcept { return value >= 0; }
    int release() { return std::exchange(value, -1); }
};
} // namespace ssho
