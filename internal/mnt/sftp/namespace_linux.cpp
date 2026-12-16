// go:build libfuse && cgo

#include "lowlevel.h"

#include <algorithm>
#include <cerrno>
#include <cstring>
#include <memory>
#include <mutex>
#include <string>
#include <unordered_map>
#include <vector>

struct node {
    fuse_ino_t parent = 0;
    std::string name;
    uint64_t refs = 0;
    std::unordered_map<std::string, fuse_ino_t> children;
};

// Each offset is a record boundary. The kernel cookie is the next entry index.
struct directory {
    std::vector<char> data;
    std::vector<size_t> offsets;
};

struct mount_state {
    uintptr_t id;
    std::mutex lock;
    fuse_ino_t next = FUSE_ROOT_ID;
    std::unordered_map<fuse_ino_t, node> nodes;
    uint64_t next_dir = DIRECTORY_HANDLE;
    std::unordered_map<uint64_t, std::shared_ptr<directory>> dirs;

    // Forgotten ancestors still anchor the paths of referenced descendants.
    void prune(fuse_ino_t ino) {
        while (ino > FUSE_ROOT_ID) {
            auto it = nodes.find(ino);
            if (it == nodes.end() || it->second.refs || !it->second.children.empty())
                break;
            auto parent = it->second.parent;
            if (parent)
                nodes.at(parent).children.erase(it->second.name);
            nodes.erase(it);
            ino = parent;
        }
    }

    void forget(fuse_ino_t ino, uint64_t count) {
        auto it = nodes.find(ino);
        if (it == nodes.end() || ino == FUSE_ROOT_ID)
            return;
        auto &refs = it->second.refs;
        refs -= std::min(refs, count);
        prune(ino);
    }
};

static mount_state *state_of(fuse_req_t req) {
    return static_cast<mount_state *>(fuse_req_userdata(req));
}

mount_state *new_state(uintptr_t id) {
    auto *s = new mount_state;
    s->id = id;
    s->nodes.emplace(FUSE_ROOT_ID, node{});
    return s;
}

void delete_state(mount_state *s) {
    delete s;
}
uintptr_t go_mount(fuse_req_t req) {
    return state_of(req)->id;
}

char *node_path(mount_state *s, fuse_ino_t ino) {
    std::lock_guard guard(s->lock);
    std::string path;
    while (ino != FUSE_ROOT_ID) {
        auto it = s->nodes.find(ino);
        if (it == s->nodes.end() || !it->second.parent)
            return nullptr;
        if (!path.empty())
            path += "/";
        const auto &part = it->second.name;
        path.append(part.rbegin(), part.rend());
        ino = it->second.parent;
    }
    std::reverse(path.begin(), path.end());
    return strdup(path.c_str());
}

fuse_ino_t remember(mount_state *s, fuse_ino_t parent, const char *name, size_t size) {
    std::lock_guard guard(s->lock);
    auto it = s->nodes.find(parent);
    if (it == s->nodes.end())
        return 0;
    auto &id = it->second.children[std::string(name, size)];
    if (!id) {
        id = ++s->next;
        auto &child = s->nodes[id];
        child.parent = parent;
        child.name.assign(name, size);
    }
    ++s->nodes.at(id).refs;
    return id;
}

void drop_lookup(mount_state *s, fuse_ino_t ino, uint64_t count) {
    std::lock_guard guard(s->lock);
    s->forget(ino, count);
}

void forget_one(fuse_req_t req, fuse_ino_t ino, uint64_t count) {
    drop_lookup(state_of(req), ino, count);
    fuse_reply_none(req);
}

void forget_many(fuse_req_t req, size_t count, fuse_forget_data *items) {
    auto *s = state_of(req);
    {
        std::lock_guard guard(s->lock);
        for (size_t j = 0; j < count; ++j)
            s->forget(items[j].ino, items[j].nlookup);
    }
    fuse_reply_none(req);
}

// Go serializes remote namespace mutations. Detach a replaced inode so a
// later FORGET for it cannot remove the replacement from the parent.
void move_node(mount_state *s, fuse_ino_t parent, const char *name, size_t size, fuse_ino_t dest,
               const char *other, size_t length) {
    std::lock_guard guard(s->lock);
    std::string from(name, size);
    std::string to = dest ? std::string(other, length) : "";
    if (parent == dest && from == to)
        return;
    auto detach = [&](fuse_ino_t p, const std::string &key) -> fuse_ino_t {
        auto it = s->nodes.find(p);
        if (it == s->nodes.end())
            return 0;
        auto entry = it->second.children.extract(key);
        if (entry.empty())
            return 0;
        auto id = entry.mapped();
        s->nodes.at(id).parent = 0;
        return id;
    };
    auto id = detach(parent, from);
    if (dest) {
        detach(dest, to);
        if (id && s->nodes.count(dest)) {
            s->nodes.at(dest).children[to] = id;
            auto &child = s->nodes.at(id);
            child.parent = dest;
            child.name = to;
        }
    }
    s->prune(parent);
}

void open_directory(fuse_req_t req, const directory_entry *entries, size_t count, const char *names,
                    size_t length) {
    auto d = std::make_shared<directory>();
    d->offsets.reserve(count + 1);
    d->offsets.push_back(0);
    d->data.reserve(length + count * 32);
    struct stat attr{};
    for (size_t i = 0; i < count; ++i) {
        attr.st_mode = entries[i].mode;
        auto name = names + entries[i].name_offset;
        auto pos = d->data.size();
        auto n = fuse_add_direntry(req, nullptr, 0, name, &attr, i + 1);
        d->data.resize(pos + n);
        fuse_add_direntry(req, d->data.data() + pos, n, name, &attr, i + 1);
        d->offsets.push_back(pos + n);
    }
    auto *s = state_of(req);
    fuse_file_info fi{};
    {
        std::lock_guard guard(s->lock);
        fi.fh = ++s->next_dir;
        s->dirs.emplace(fi.fh, d);
    }
    if (fuse_reply_open(req, &fi)) {
        std::lock_guard guard(s->lock);
        s->dirs.erase(fi.fh);
    }
}

void read_directory(fuse_req_t req, fuse_ino_t, size_t size, off_t off, fuse_file_info *fi) {
    auto *s = state_of(req);
    std::shared_ptr<directory> d;
    {
        std::lock_guard guard(s->lock);
        auto it = s->dirs.find(fi->fh);
        if (it != s->dirs.end())
            d = it->second;
    }
    if (!d || off < 0 || size_t(off) >= d->offsets.size()) {
        fuse_reply_err(req, d ? EINVAL : EBADF);
        return;
    }
    auto start = d->offsets[off];
    auto end = std::upper_bound(d->offsets.begin() + off, d->offsets.end(), start + size);
    auto n = *std::prev(end) - start;
    fuse_reply_buf(req, n ? d->data.data() + start : nullptr, n);
}

void release_directory(fuse_req_t req, fuse_ino_t, fuse_file_info *fi) {
    auto *s = state_of(req);
    {
        std::lock_guard guard(s->lock);
        s->dirs.erase(fi->fh);
    }
    fuse_reply_err(req, 0);
}
