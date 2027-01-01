#pragma once

#include "export_platform.hpp"
#include "export_request.hpp"
#include <format>
#include <set>

namespace ssho::export_server {
// A location borrows a mount and a starting directory for one operation.
// Only a successful walk or open pins the resolved object in the session.
struct export_tree {
    bool read_only{true};
    fs::path cwd;
    bool exclude_tree{};
    std::map<str, selected_root> scopes;

    export_tree() = default;

    export_tree(fio::dir root, bool ro, fs::path initial, bool exclude)
        : read_only(ro), cwd(std::move(initial)), exclude_tree(exclude) {
        scopes.emplace(str{}, selected_root{std::move(root), nullptr, "/"});
    }

    // Only local and reverse exports bind a single directory at /.
    bool fixed() const { return scopes.begin()->first.empty(); }

    void grant(str key, selected_root root) {
        auto &name = root.name;
        if (str_view(root.platform) == "windows" && name.size() >= 3 && name[2] == ':') {
            name[1] = char(name[1] | 32);
            name.erase(2, 1);
        }
        scopes.emplace(std::move(key), std::move(root));
    }

    selected_root *scope_for(str_view name) {
        selected_root *best{};
        for (auto &[key, scope] : scopes) {
            const auto &root = scope.name;
            if (root != "/" && name != root &&
                !(name.starts_with(root) && name[root.size()] == '/')) continue;
            if (!best || root.size() > best->name.size()) best = &scope;
        }
        return best;
    }

    // A missing path is a directory only if it leads to an active grant.
    opt<std::set<str>> children(str_view name) {
        if (fixed()) return {};
        require(valid_export_path(name), code::denied);
        if (auto root = scope_for(name); root && (name != "/" || root->drives.empty())) return {};
        std::set<str> names;
        const str prefix = name == "/" ? "/" : str(name) + "/";
        for (const auto &[key, scope] : scopes) {
            if (name == "/")
                for (const auto &[drive, handle] : scope.drives) names.emplace(1, drive);
            if (scope.name.starts_with(prefix) && scope.name.size() > prefix.size()) {
                auto rest = str_view(scope.name).substr(prefix.size());
                names.emplace(rest.substr(0, rest.find('/')));
            }
        }
        require(!names.empty(), code::missing);
        return names;
    }

    str select(str_view request) {
        if (!request.starts_with("S") || request.size() <= 10)
            throw std::invalid_argument("Expected a mount grant");
        str key(request.substr(1, 8));
        request.remove_prefix(9);
        if ((request.front() != 'r' && request.front() != 'w') ||
            !valid_mount_root(request.substr(1)))
            throw std::invalid_argument("Invalid mount root");
        read_only = request.front() == 'r';
        auto home = export_host::login_home();
        auto selected = select_root(request.substr(1), home);
        auto login = wire_path(home);
        if (!valid_resolved_root(login) || !valid_resolved_root(selected.name))
            throw std::runtime_error("Invalid export directory");
        auto description = std::format("\n{}\n{}\n{}", selected.platform, login, selected.name);
        grant(std::move(key), std::move(selected));
        return description;
    }

    struct location {
        const fio::dir &root;
        fs::path path;
        const selected_root *scope;
    };

    location resolve(str_view name) {
        require(fixed() || valid_export_path(name), code::denied);
        auto root = scope_for(name);
        require(root, code::missing);
        if (!root->drives.empty()) {
            require(name.size() >= 2 && (name.size() == 2 || name[2] == '/'), code::missing);
            auto it = root->drives.find(name[1]);
            require(it != root->drives.end(), code::missing);
            if (!it->second) it->second.emplace(fio::dir::open(str{it->first, ':', '/'}));
            return {*it->second, relative_path(name.substr(2)), root};
        }
        auto path = relative_path(root->name == "/" ? name : name.substr(root->name.size()));
        if (!cwd.empty() && !name.starts_with('/'))
            path = path == "." ? cwd : cwd / path;
        if (exclude_tree) {
            const auto first = *path.begin();
            require(!management_name(first) && !management_alias(first), code::denied);
        }
        return {root->handle, std::move(path), root};
    }

    location writable_path(str_view name) {
        auto loc = resolve(name);
        require(loc.path.has_filename() && loc.path.filename() != ".", code::denied);
        loc.path.make_preferred();
        return loc;
    }

    void mkdir(str_view name) {
        auto loc = writable_path(name);
        export_fs::mkdir(loc.root, loc.path);
    }

    void remove(str_view name, bool directory) {
        auto loc = writable_path(name);
        export_fs::remove(loc.root, loc.path, directory);
    }

    void rename(str_view source, str_view dest, bool replace) {
        auto from = writable_path(source);
        auto to = writable_path(dest);
        require(&from.root == &to.root, code::denied);
        export_fs::rename(from.root, from.path, to.path, replace);
    }
};
} // namespace ssho::export_server
