#pragma once

#include "coroutines.hpp"
#include "export_fs.hpp"
#include <algorithm>

namespace ssho::export_fs {
struct changes {
    bool reset{};
    vec<str> paths;

    void add(const str &name) {
        if (!reset && std::ranges::find(paths, name) == paths.end())
            paths.push_back(name);
    }
};

class directory_watches {
    struct state;
    box<state> impl;
public:
    explicit directory_watches(csio::io_context &);
    ~directory_watches();
    void replace(fio::dir, str name, str_view remove);
    task<changes> next();
};
} // namespace ssho::export_fs
