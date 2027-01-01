#pragma once

#include "export_platform.hpp"
#include "export_request.hpp"
#include <set>

namespace ssho::export_server {
// A grant owns a confined native directory. Fid zero is the synthetic
// namespace above attached trees and cannot open or mutate host files.
struct export_tree {
    bool read_only{true};
    fs::path cwd;
    bool exclude_tree{};
    opt<selected_root> local;
    std::map<sfs::fid, selected_root> roots;

    export_tree() = default;
    export_tree(fio::dir root, bool ro, fs::path initial, bool exclude)
        : read_only(ro), cwd(std::move(initial)), exclude_tree(exclude),
          local(selected_root{std::move(root), nullptr, "/"}) {}

    struct location {
        const fio::path_handle &base;
        fs::path name;
        const selected_root *scope;
        bool filter_root;
    };

    static location beneath(const fio::path_handle &base, fs::path path,
                            const selected_root *scope, bool filter) {
        if (filter) {
            const auto first = *path.begin();
            require(!management_name(first) && !management_alias(first), code::denied);
        }
        filter = filter && path == ".";
        return {base, std::move(path), scope, filter};
    }

    location resolve(selected_root &root, str_view name) {
        if (!root.drives.empty()) {
            require(!name.empty() && (name.size() == 1 || name[1] == '/'), code::missing);
            auto it = root.drives.find(name.front());
            require(it != root.drives.end(), code::missing);
            if (!it->second) it->second.emplace(fio::dir::open(str{it->first, ':', '/'}));
            return {*it->second, relative_path(name.substr(1)), &root, false};
        }
        require(!root.platform || !name.starts_with('/'), code::denied);
        auto path = relative_path(name);
        if (!cwd.empty() && !name.empty() && !name.starts_with('/'))
            path = path == "." ? cwd : cwd / path;
        return beneath(root.handle, std::move(path), &root, exclude_tree);
    }

    opt<std::set<str>> children(sfs::fid base, str_view name) const {
        if (base) {
            auto it = roots.find(base);
            if (it == roots.end() || it->second.drives.empty() || !name.empty()) return {};
            std::set<str> names;
            for (const auto &[drive, handle] : it->second.drives) names.emplace(1, drive);
            return names;
        }
        require(valid_export_path(name), code::denied);
        const str prefix = name == "/" ? "/" : str(name) + "/";
        std::set<str> names;
        for (auto &[id, root] : roots) {
            if (!root.name.starts_with(prefix) || root.name.size() <= prefix.size()) continue;
            auto rest = str_view(root.name).substr(prefix.size());
            names.emplace(rest.substr(0, rest.find('/')));
        }
        require(!names.empty(), code::missing);
        return names;
    }
};
} // namespace ssho::export_server
