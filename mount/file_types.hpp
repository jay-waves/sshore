#pragma once

#include <filesystem>

namespace ssho {
namespace fs = std::filesystem;
namespace fio {
enum class creation { open_existing, only_if_not_exist, if_needed };

enum class access { inspect, inspect_link, enumerate, watch, read, write, attributes, resize, remove, remove_dir, rename };
} // namespace fio
} // namespace ssho
