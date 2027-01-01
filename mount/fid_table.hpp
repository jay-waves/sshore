#pragma once

#include "export_tree.hpp"
#include <atomic>
#include <variant>

namespace ssho::export_server {
// A walked path carries no data rights. Each open owns independent access
// rights and an extent hint, even when hard links share a read claim.
struct open_file {
    fio::file f;
    std::shared_ptr<fio::read_claim> claim;
    alignas(std::atomic_ref<u64>::required_alignment) u64 extent_hint{};
};

struct walked_path {
    fio::path_handle node;
    bool filter_root;
};

class fid_table {
    struct binding {
        const selected_root *scope;
        std::variant<walked_path, open_file> object;
    };
    // Only the stream owner changes bindings, between concurrent read groups.
    hash_map<sfs::fid, binding> refs;

    binding &find(sfs::fid id) {
        auto it = refs.find(id);
        require(it != refs.end(), code::failure);
        return it->second;
    }

public:
    void check_new(sfs::fid id) const {
        require(id != sfs::root_fid && !refs.contains(id), code::malformed);
        require(refs.size() < 1024, code::failure);
    }

    void bind(sfs::fid id, const selected_root *scope, auto object) {
        refs.emplace(id, binding{scope, std::move(object)});
    }

    open_file &file_for(sfs::fid id) {
        auto file = std::get_if<open_file>(&find(id).object);
        require(file != nullptr, code::denied);
        return *file;
    }

    fio::metadata stat(sfs::fid id) {
        auto &object = find(id).object;
        if (auto path = std::get_if<walked_path>(&object)) return path->node.stat();
        auto &file = std::get<open_file>(object);
        auto info = file.f.stat();
        std::atomic_ref(file.extent_hint).store(info.size, std::memory_order_relaxed);
        return info;
    }

    struct target {
        const fio::path_handle &base;
        fs::path name;
        const selected_root *scope;
        bool filter_root;
    };

    target resolve(export_tree &tree, sfs::fid base, str_view name) {
        if (base == sfs::root_fid) {
            auto loc = tree.resolve(name);
            bool filter = tree.exclude_tree && loc.path == ".";
            return {loc.root, std::move(loc.path), loc.scope, filter};
        }
        auto &ref = find(base);
        auto path = std::get_if<walked_path>(&ref.object);
        require(path && !name.starts_with('/') && name.size() <= max_root, code::denied);
        auto relative = relative_path(name);
        if (path->filter_root) {
            const auto first = *relative.begin();
            require(!management_name(first) && !management_alias(first), code::denied);
        }
        bool filter = path->filter_root && relative == ".";
        return {path->node, std::move(relative), ref.scope, filter};
    }

    void clunk(sfs::fid id) {
        auto node = refs.extract(id);
        require(!node.empty(), code::failure);
        if (auto file = std::get_if<open_file>(&node.mapped().object)) file->f.close();
    }

    void revoke(const selected_root &scope) {
        std::erase_if(refs, [&](const auto &item) { return item.second.scope == &scope; });
    }

    std::shared_ptr<fio::read_claim> claim_for(const fio::file &f) {
        auto key = f.identity();
        for (const auto &[id, ref] : refs) {
            auto item = std::get_if<open_file>(&ref.object);
            if (item && item->claim->key == key && item->claim->owned()) return item->claim;
        }
        return std::make_shared<fio::read_claim>(key, f.writable());
    }
};
} // namespace ssho::export_server
