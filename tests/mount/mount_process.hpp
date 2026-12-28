#pragma once
#include "types.hpp"
#include <filesystem>
#include <functional>
#include <random>
#include <stdexcept>

namespace ssho {
struct mount_fixture {
    std::filesystem::path original = std::filesystem::current_path();
    std::filesystem::path root;

    explicit mount_fixture(std::filesystem::path base = std::filesystem::temp_directory_path())
        : root(base / ("ssho-test-" + std::to_string(std::random_device{}()))) {
        if (!std::filesystem::create_directory(root))
            throw std::runtime_error("test directory already exists");
    }
    ~mount_fixture() {
        std::error_code ec;
        std::filesystem::current_path(original, ec);
        std::filesystem::remove_all(root, ec);
    }
};

struct export_options {
    std::filesystem::path root = ".";
    bool readonly{}, filter{};
    usize samples{};
};

void with_export(const std::filesystem::path &, const export_options &, const std::function<void()> &);
} // namespace ssho
