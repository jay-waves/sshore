#pragma once
#include "types.hpp"
#include <filesystem>

namespace ssho {
void with_export(const std::filesystem::path &executable, str_view scenario, usize count);
void benchmark(str_view scenario, usize count);
}
