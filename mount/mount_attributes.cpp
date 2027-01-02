#include "mount_session.hpp"

namespace ssho {
using namespace mount_detail;

int mount_client::stat(str_view path, attrs &info) {
    auto guard = impl->queue.acquire();
    if (!impl->apply_changes()) return -EIO;
    auto subscription = impl->watches.prepare(mount_parent(path));
    const auto epoch = impl->cache.generation;
    auto [base, name] = impl->mounts.locate(path);
    const auto ref = impl->mounts.reference({base, name});
    if (!subscription)
        if (auto hit = impl->cache.stat(ref, info)) return *hit;
    opt<attrs> value;
    int rc = impl->call(std::move(subscription), msg::getattr{base, name, u8(sfs::view::link)},
                        [&](u32, response &r) { value = describe(r); }, &guard);
    if (epoch == impl->cache.generation) {
        if (!rc && value) impl->cache.publish(ref, *value);
        if (rc == -ENOENT)
            if (auto edge = impl->cache.parent(ref)) impl->cache.bind(*edge, {});
    }
    if (rc) return rc;
    if (!value) return -EOPNOTSUPP;
    info = *value;
    return 0;
}

int mount_client::file::stat(attrs &info, bool fresh) {
    if (!handle) return -EBADF;
    auto guard = impl->queue.acquire();
    if (!impl->apply_changes()) return -EIO;
    if (!fresh) {
        if (auto hit = impl->cache.attributes(key(), steady_clock::now(), true)) {
            info = *hit;
            return 0;
        }
    }
    auto subscription = impl->watches.prepare(watch_path);
    const auto epoch = impl->cache.generation;
    opt<attrs> value;
    int rc = impl->call(std::move(subscription), msg::getattr{handle, {}},
                        [&](u32, response &r) { value = describe(r); }, &guard);
    if (rc) return rc;
    if (!value || value->id.path != identity.path) return -EIO;
    if (epoch == impl->cache.generation) impl->cache.remember(key(), *value);
    info = *value;
    return 0;
}

int mount_client::readlink(const char *path, char *out, size_t capacity) {
    if (!capacity)
        return -EINVAL;
    auto guard = impl->queue.acquire();
    auto [base, name] = impl->mounts.locate(path);
    return impl->call(msg::readlink{base, name}, [&](u32, response &r) {
        out[r.string().copy(out, capacity - 1)] = 0;
    }, &guard);
}

u64 mount_client::metadata_epoch() {
    auto guard = impl->queue.acquire();
    impl->apply_changes();
    return impl->cache.generation;
}

int mount_client::space(filesystem_space &out) {
    auto guard = impl->queue.acquire();
    if (!impl->apply_changes())
        return -EIO;
    const auto epoch = impl->cache.generation;
    if (steady_clock::now() < impl->cache.volume_expires) {
        out = impl->cache.volume;
        return 0;
    }
    int rc = impl->call(msg::statfs{impl->mounts.roots.begin()->second.id}, [&](u32, response &r) {
        arr<u64, 11> v;
        for (auto &x : v) x = r.number<u64>();
        out = {v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7], v[10]};
    }, &guard);
    if (rc) return rc;
    if (epoch == impl->cache.generation) {
        impl->cache.volume = out;
        impl->cache.volume_expires = steady_clock::now() + read_lease;
    }
    return 0;
}

int mount_client::file::try_lock(lock_type type, u64 start, u64 length) {
    if (!handle) return -EBADF;
    auto guard = impl->queue.acquire();
    bool blocked{};
    int rc = impl->call(msg::lock{handle, u8(type), start, length}, [&](u32, response &r) {
        blocked = r.number<u8>() != 0;
    }, &guard);
    return rc ? rc : blocked ? -EAGAIN : 0;
}

int mount_client::setattr(str_view path, attribute_update change, attrs *updated) {
    return impl->update_attributes({0, path}, change, updated);
}

int mount_client::file::setattr(attribute_update change, attrs *updated) {
    return handle ? impl->update_attributes({handle, {}}, change, updated, this) : -EBADF;
}

int mount_client::state::update_attributes(address object, attribute_update change, attrs *updated, file *owner) {
    if (!mounts.writable) return -EROFS;
    if (change.shrink_only && (!change.size || change.atime || change.mtime || change.mode || change.read_only))
        return -EINVAL;
    u32 options = 0;
    if (change.shrink_only)
        options |= update::shrink_only;
    if (change.read_only)
        options |= *change.read_only ? update::protect : update::unprotect;
    if (change.atime.has_value() != change.mtime.has_value())
        options |= change.atime ? update::omit_write : update::omit_access;

    auto guard = queue.acquire();
    auto target = route(object);
    const auto ref = owner ? named_object{owner->key(), {}} : mounts.reference(target);
    const auto prior = cache.resolve(ref);
    u32 fields = (change.size ? sfs::attr_size : 0) | (change.mode ? sfs::attr_mode : 0) |
                 (change.atime || change.mtime ? sfs::attr_times : 0);
    msg::setattr req{
        .base = target.base, .path = target.path, .options = options,
        .flags = fields, .size = change.size.value_or(0), .mode = change.mode.value_or(0) & 07777,
        .atime = change.atime.value_or(0), .mtime = change.mtime.value_or(0)
    };
    opt<attrs> value;
    const auto epoch = cache.generation;
    int rc = call(req, [&](u32, response &r) { value = describe(r); }, &guard);
    const bool current = epoch == cache.generation;
    if (rc || !value || (owner && owner->identity.path != value->id.path)) {
        if (prior) cache.modified(*prior);
        else cache.invalidate();
        return rc ? rc : -EIO;
    }
    cache.modified({ref.base.first, value->id.path});
    if (current) cache.publish(ref, *value);
    if (updated) *updated = *value;
    return 0;
}
} // namespace ssho
