#pragma once

#include "export_tree.hpp"
#include <atomic>
#include <memory>
#include <variant>

namespace ssho::export_server {
// A walked path carries no data rights. Each open owns independent access
// rights and an extent hint, even when hard links share a read claim.
struct open_file {
    fio::file f;
    std::shared_ptr<fio::read_claim> claim;
    alignas(std::atomic_ref<u64>::required_alignment) u64 extent_hint{};
};

using file_pin = std::shared_ptr<open_file>;

struct walked_path {
    fio::path_handle node;
    bool filter_root;
    std::shared_ptr<walked_path> parent;
    unsigned depth{};
};

struct walk_result {
    vec<qid> steps;
    opt<fio::metadata> info;
};

class fid_table {
    using node = std::shared_ptr<walked_path>;
    export_tree &tree;
    struct binding {
        const selected_root *scope;
        std::variant<node, file_pin> object;
    };
    // Only the executor holds pins. Disk workers borrow from the READ coroutine.
    hash_map<sfs::fid, binding> refs;

    binding &find(sfs::fid id) {
        auto it = refs.find(id);
        require(it != refs.end(), code::failure);
        return it->second;
    }

public:
    explicit fid_table(export_tree &tree) : tree(tree) {}

    void check_new(sfs::fid id) const {
        require(id != sfs::root_fid && !tree.roots.contains(id) && !refs.contains(id), code::malformed);
        require(refs.size() < 1024, code::failure);
    }

    void bind(sfs::fid id, const selected_root *scope, auto object) {
        refs.insert_or_assign(id, binding{scope, std::move(object)});
    }

    const file_pin &file_for(sfs::fid id) {
        auto file = std::get_if<file_pin>(&find(id).object);
        require(file != nullptr, code::denied);
        return *file;
    }

    fio::metadata stat(sfs::fid id) {
        auto &object = find(id).object;
        if (auto path = std::get_if<node>(&object)) return (*path)->node.stat();
        auto &file = *std::get<file_pin>(object);
        auto info = file.f.stat();
        std::atomic_ref(file.extent_hint).store(info.size, std::memory_order_relaxed);
        return info;
    }

    const fio::fd &descriptor(sfs::fid id) {
        if (auto it = tree.roots.find(id); it != tree.roots.end()) return it->second.handle;
        auto &object = find(id).object;
        if (auto path = std::get_if<node>(&object)) return (*path)->node;
        return std::get<file_pin>(object)->f;
    }

    export_tree::location resolve(sfs::fid base, str_view name) {
        // The virtual namespace can enumerate grant ancestors, but has
        // no native directory. Reject traversal before consulting live fids.
        if (base == sfs::root_fid) {
            require(valid_export_path(name), code::denied);
            throw failure{code::missing};
        }
        require(name.size() <= max_root, code::denied);
        if (auto it = tree.roots.find(base); it != tree.roots.end())
            return tree.resolve(it->second, name);
        auto &ref = find(base);
        auto path = std::get_if<node>(&ref.object);
        require(path && !name.starts_with('/'), code::denied);
        const auto &pinned = **path;
        if (name.empty()) return {pinned.node, {}, ref.scope, pinned.filter_root};
        return export_tree::beneath(pinned.node, relative_path(name), ref.scope, pinned.filter_root);
    }

    export_tree::location entry(sfs::fid base, str_view name) {
        auto loc = resolve(base, name);
        require(loc.name.has_filename() && loc.name.filename() != ".", code::denied);
        loc.name.make_preferred();
        return loc;
    }

    // A partial walk reports the successful prefix but publishes no new
    // binding. Clones share the pinned ancestry, never a reconstructed path.
    walk_result walk(sfs::fid base, sfs::fid dest, str_view names) {
        if (base != dest) check_new(dest);
        require(names.size() <= max_root && !names.starts_with('/'), code::denied);
        node current;
        const selected_root *scope;
        auto root = tree.roots.find(base);
        if (root != tree.roots.end()) {
            if (base == dest && names.empty()) return {{}, root->second.handle.stat()};
            require(base != dest, code::denied);
            scope = &root->second;
            if (scope->drives.empty())
                current = std::make_shared<walked_path>(scope->handle.clone(), tree.exclude_tree, nullptr, 0u);
            else require(!names.empty(), code::unsupported);
        } else {
            auto &ref = find(base);
            auto path = std::get_if<node>(&ref.object);
            require(path != nullptr, code::denied);
            scope = ref.scope;
            current = *path;
        }
        walk_result result;
        auto info = current ? current->node.stat() : fio::metadata{};
        while (!names.empty()) {
            auto component = names.substr(0, names.find('/'));
            require(!component.empty() && result.steps.size() < 256);
            try {
                if (current) require(info.id.type == 0x80, code::missing);
                if (!current) {
                    auto loc = tree.resolve(root->second, component);
                    current = std::make_shared<walked_path>(loc.base.clone(), false, nullptr, 0u);
                } else if (component == "..") {
                    if (current->parent) current = current->parent;
                } else if (component != ".") {
                    require(current->depth < 256, code::failure);
                    auto loc = export_tree::beneath(current->node, relative_path(component), scope, current->filter_root);
                    current = std::make_shared<walked_path>(loc.base.walk(loc.name), false, current, current->depth + 1);
                }
                info = current->node.stat();
            } catch (const std::system_error &) {
                if (result.steps.empty()) throw;
                return result;
            } catch (failure) {
                if (result.steps.empty()) throw;
                return result;
            }
            result.steps.push_back(info.id);
            names.remove_prefix(component.size());
            if (!names.empty()) names.remove_prefix(1);
        }
        result.info = info;
        bind(dest, scope, std::move(current));
        return result;
    }

    fio::metadata update(sfs::fid id, str_view name, fio::access_mask mode, auto apply) {
        auto transient = [&](const fio::file &f) {
            if (mode == fio::access::resize) claim_for(f);
            return apply(f);
        };
        if (!name.empty()) {
            auto loc = entry(id, name);
            return transient(fio::open_file(loc.base, loc.name, mode));
        }
        auto &object = find(id).object;
        if (auto file = std::get_if<file_pin>(&object)) return apply((*file)->f);
        return transient(fio::reopen(std::get<node>(object)->node, mode));
    }

    void clunk(sfs::fid id) {
        if (auto it = tree.roots.find(id); it != tree.roots.end()) {
            it->second.revoked.request_stop();
            revoke(it->second);
            tree.roots.erase(it);
            return;
        }
        close(id);
    }

    void close(sfs::fid id) {
        auto removed = refs.extract(id);
        require(!removed.empty(), code::failure);
        // Report native close errors when possible. A pending READ owns final release otherwise.
        auto file = std::get_if<file_pin>(&removed.mapped().object);
        if (file && file->use_count() == 1) (*file)->f.close();
    }

    void revoke(const selected_root &scope) {
        std::erase_if(refs, [&](const auto &item) { return item.second.scope == &scope; });
    }

    std::shared_ptr<fio::read_claim> claim_for(const fio::file &f) {
        auto key = f.identity();
        for (const auto &[id, ref] : refs) {
            auto item = std::get_if<file_pin>(&ref.object);
            if (!item) continue;
            const auto &claim = (*item)->claim;
            if (claim && claim->key == key && claim->owned()) return claim;
        }
        return std::make_shared<fio::read_claim>(key, f.writable());
    }
};
} // namespace ssho::export_server
