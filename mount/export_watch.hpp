#pragma once

#include "export_fs.hpp"

namespace ssho::export_fs {
class directory_watches {
    struct state;
    box<state> impl;
public:
    using notify = void (*)(str_view);
    explicit directory_watches(notify);
    ~directory_watches();
    void replace(directory, str name, str_view remove);
};
} // namespace ssho::export_fs
