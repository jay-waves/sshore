#include "mount_session.hpp"

namespace ssho {
using namespace mount_detail;

// Only the mount adapter translates absolute kernel names. Ordinary RPCs
// carry the most specific attachment and its relative suffix.
address mount_detail::attachments::locate(str_view path) const {
    if (!ssh) return {roots.begin()->second.id, path};
    const attachment *best{};
    for (auto &[key, grant] : roots) {
        if (mount_subtree(grant.prefix, path) && (!best || grant.prefix.size() > best->prefix.size()))
            best = &grant;
    }
    if (!best) return {sfs::root_fid, path};
    auto relative = path.substr(best->prefix.size());
    if (relative.starts_with('/')) relative.remove_prefix(1);
    return {best->id, relative};
}

named_object mount_detail::attachments::reference(address target) const {
    auto [id, path] = target;
    if (path.starts_with('/')) path.remove_prefix(1);
    if (!id) return {{0, virtual_root}, path};
    for (const auto &[key, root] : roots)
        if (root.id == id) return {{id, root.root_qid}, path};
    throw std::logic_error("unknown attachment");
}

str mount_detail::attachments::attached(str_view key, file_id id, response &r) {
    const auto a = r.decode<sfs::attached>();
    if (a.writable > 1 || (ssh && writable != bool(a.writable)) ||
        !valid_resolved_root(a.root) || a.host.empty() || a.host.size() > 255 ||
        a.host == "." || a.host == ".." ||
        a.host.find_first_not_of("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") != str::npos)
        throw std::runtime_error("Invalid export attachment");
    if (roots.empty()) {
        writable = a.writable;
        hostname = a.host;
        home = a.home;
        root = a.root;
        windows_paths = a.platform == "windows";
        if (ssh && ((!windows_paths && a.platform != "unix") || !valid_resolved_root(home)))
            throw std::runtime_error("Invalid export platform");
        notifications = a.features & 1;
        leases = a.features & 4;
        if (a.features & ~7u)
            throw std::runtime_error("Invalid export features");
    }
    roots.emplace(str(key), attachment{id, mount_prefix(str(a.root), windows_paths), a.id.path});
    return str(a.root);
}

expected<entry, int> mount_client::resolve(const str &path) {
    if (path.empty() || path.contains('\0'))
        return std::unexpected(-EINVAL);
    auto guard = impl->queue.acquire();
    auto [base, name] = impl->mounts.locate(path);
    return impl->query(guard, msg::resolve{base, name}, [](response &r) {
        auto name = r.string();
        auto info = describe(r);
        if (!info || !valid_export_path(name)) throw std::runtime_error("invalid mount entry");
        return entry{str(name), *info};
    });
}

opt<str> mount_client::attach(str_view key, str_view path) {
    auto guard = impl->queue.acquire();
    if (impl->mounts.roots.contains(key)) return {};
    auto id = impl->next_fid++;
    str resolved;
    if (impl->call(msg::attach{id, u8(impl->mounts.writable), path}, [&](u32, response &r) {
            resolved = impl->mounts.attached(key, id, r);
        })) return {};
    impl->watches.invalidate();
    return resolved;
}

bool mount_client::detach(str_view key) {
    auto guard = impl->queue.acquire();
    auto it = impl->mounts.roots.find(key);
    if (it == impl->mounts.roots.end() || impl->mounts.roots.size() == 1) return false;
    if (impl->call(msg::clunk{it->second.id})) return false;
    impl->mounts.roots.erase(it);
    impl->watches.invalidate();
    return true;
}

expected<bool, int> mount_client::match_sha256(const str &path, const arr<u8, 32> &digest) {
    auto guard = impl->queue.acquire();
    auto [base, name] = impl->mounts.locate(path);
    return impl->query(guard, msg::match{base, name, {reinterpret_cast<const char *>(digest.data()), digest.size()}},
                       [](response &r) { return r.number<u8>() == 1; });
}

int mount_client::mkdir(name entry, unsigned mode) {
    if (!impl->mounts.writable) return -EROFS;
    auto guard = impl->queue.acquire();
    auto target = impl->resolve_name(entry);
    if (!target) return target.error();
    auto &cache = impl->cache;
    const auto ref = impl->reference(entry, *target);
    const auto edge = cache.parent(ref);
    const auto epoch = cache.generation;
    opt<attrs> info;
    int rc = impl->call(msg::mkdir{target->base, target->path, mode},
                        [&](u32, response &r) { info = describe(r); }, &guard);
    const bool current = epoch == cache.generation;
    cache.changed();
    if (edge) cache.forget(*edge);
    if (!rc && current && info) cache.publish(ref, *info);
    return rc;
}

int mount_client::remove(name entry, bool directory) {
    if (!impl->mounts.writable) return -EROFS;
    auto guard = impl->queue.acquire();
    auto target = impl->resolve_name(entry);
    if (!target) return target.error();
    auto &cache = impl->cache;
    const auto edge = cache.parent(impl->reference(entry, *target));
    int rc = impl->call(msg::unlinkat{target->base, target->path, u8(directory)}, {}, &guard);
    cache.changed();
    if (edge) cache.forget(*edge);
    return rc;
}

int mount_client::rename(name from, name to, bool replace) {
    if (!impl->mounts.writable) return -EROFS;
    auto guard = impl->queue.acquire();
    auto src = impl->resolve_name(from);
    if (!src) return src.error();
    auto dst = impl->resolve_name(to);
    if (!dst) return dst.error();
    auto &cache = impl->cache;
    const auto source = impl->reference(from, *src);
    const auto target = impl->reference(to, *dst);
    const auto old_name = cache.parent(source);
    const auto new_name = cache.parent(target);
    const auto moved = cache.resolve(source);
    const auto epoch = cache.generation;
    int rc = impl->call(msg::renameat{src->base, src->path, dst->base, dst->path, u8(replace)}, {}, &guard);
    const bool current = epoch == cache.generation;
    cache.changed();
    if (old_name) cache.forget(*old_name);
    if (new_name) cache.forget(*new_name);
    if (!rc && current && moved && new_name && moved->first == new_name->base.first)
        cache.bind(*new_name, moved->second);
    return rc;
}
} // namespace ssho
