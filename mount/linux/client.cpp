#define FUSE_USE_VERSION 35
#include <fuse3/fuse.h>
#include "mount_client.hpp"
#include "mount_protocol.hpp"
#include "mount_point.hpp"
#include <cerrno>
#include <ctime>
#include <csignal>
#include <pthread.h>
#include <thread>
#include <fcntl.h>
#include <iostream>
#include <linux/fs.h>
#include <unistd.h>

namespace ssho {
struct fuse_mount_state {
    mount_client &remote;
    mount_lifetime &lifetime;
    pthread_t owner = pthread_self();
    std::jthread monitor;
};

static mount_client &remote() {
    return static_cast<fuse_mount_state *>(fuse_get_context()->private_data)->remote;
}

static struct stat describe(const attrs &info) {
    static const auto uid = getuid();
    static const auto gid = getgid();
    struct stat st{};
    st.st_mode = (info.directory ? S_IFDIR : info.symlink ? S_IFLNK : S_IFREG) | info.permissions;
    if (!remote().read_write())
        st.st_mode &= ~0222;
    st.st_atime = info.atime;
    st.st_uid = uid;
    st.st_gid = gid;
    st.st_nlink = 1;
    st.st_ino = info.id.path;
    st.st_size = info.filesize;
    st.st_mtime = info.mtime;
    return st;
}

struct opened {
    mount_client::file object;
    directory_snapshot entries;
};

static opened &handle(fuse_file_info *fi) {
    return *reinterpret_cast<opened *>(fi->fh);
}

static int release(fuse_file_info *fi) {
    box<opened> file(&handle(fi));
    fi->fh = 0;
    return file->object.close();
}

static int set_attributes(const char *path, fuse_file_info *fi, attribute_update change) {
    return fi && fi->fh && handle(fi).object ? handle(fi).object.setattr(change) : remote().setattr(path, change);
}

static int open_file(const char *path, fuse_file_info *fi, int flags, mode_t mode) {
    auto file = std::make_unique<opened>();
    if (int rc = remote().open(path, file->object, flags, mode & 0777))
        return rc;
    fi->fh = reinterpret_cast<uintptr_t>(file.release());
    return 0;
}

static void enable_writes(fuse_operations &ops) {
    ops.create = [](const char *path, mode_t mode, fuse_file_info *fi) {
        return open_file(path, fi, fi->flags | O_CREAT | O_EXCL, mode);
    };
    ops.write = [](const char *, const char *data, size_t size, off_t offset, fuse_file_info *fi) {
        return handle(fi).object.write(offset, data, size);
    };
    ops.fsync = [](const char *, int, fuse_file_info *fi) {
        return handle(fi).object.sync();
    };
    ops.truncate = [](const char *path, off_t size, fuse_file_info *fi) {
        if (size < 0) return -EINVAL;
        attribute_update change{};
        change.size = size;
        return set_attributes(path, fi, change);
    };
    ops.chmod = [](const char *path, mode_t mode, fuse_file_info *fi) {
        attribute_update change{};
        change.mode = mode;
        return set_attributes(path, fi, change);
    };
    ops.utimens = [](const char *path, const timespec times[2], fuse_file_info *fi) {
        attribute_update change{};
        const auto now = time(nullptr);
        for (int i = 0; i < 2; ++i) {
            if (times[i].tv_nsec == UTIME_OMIT)
                continue;
            auto seconds = times[i].tv_nsec == UTIME_NOW ? now : times[i].tv_sec;
            if (seconds < 0 || seconds > UINT32_MAX)
                return -EOVERFLOW;
            (i ? change.mtime : change.atime) = u32(seconds);
        }
        return set_attributes(path, fi, change);
    };
    ops.mkdir = [](const char *path, mode_t mode) {
        return remote().mkdir(path, mode & 0777);
    };
    ops.unlink = [](const char *path) { return remote().remove(path, false); };
    ops.rmdir = [](const char *path) { return remote().remove(path, true); };
    ops.rename = [](const char *from, const char *to, unsigned flags) {
        if (flags & ~RENAME_NOREPLACE)
            return -EOPNOTSUPP;
        return remote().rename(from, to, flags == 0);
    };
}

int serve_mount(mount_client &mount, mount_lifetime &lifetime) {
    mount.start_prefetch();
    mount_directory directory;
    lifetime.destination = directory.prepare(lifetime.hostname);
    fuse_operations ops{};
    ops.init = [](fuse_conn_info *, fuse_config *config) -> void * {
        auto state = static_cast<fuse_mount_state *>(fuse_get_context()->private_data);
        config->use_ino = 1;
        // Only positive names survive a path walk. Attributes and data use the live session.
        config->direct_io = 1;
        config->attr_timeout = config->negative_timeout = 0;
        config->entry_timeout = std::chrono::duration<double>(read_lease).count();
        state->lifetime.announce(state->remote);
        state->monitor = std::jthread([state](std::stop_token stop) {
            state->lifetime.wait(state->remote, stop);
            // Wake the FUSE loop even when no filesystem requests are pending.
            if (!stop.stop_requested())
                pthread_kill(state->owner, SIGTERM);
        });
        return state;
    };
    ops.statfs = [](const char *, struct statvfs *st) {
        filesystem_space v{};
        if (int rc = remote().space(v))
            return rc;
        *st = {};
        st->f_bsize = v.f_bsize;
        st->f_frsize = v.f_frsize;
        st->f_blocks = v.f_blocks;
        st->f_bfree = v.f_bfree;
        st->f_bavail = v.f_bavail;
        st->f_files = v.f_files;
        st->f_ffree = v.f_ffree;
        st->f_favail = v.f_favail;
        st->f_namemax = v.f_namemax;
        return 0;
    };
    ops.readlink = [](const char *path, char *out, size_t size) {
        return remote().readlink(path, out, size);
    };
    ops.getattr = [](const char *path, struct stat *st, fuse_file_info *fi) {
        attrs info{};
        int rc = fi && fi->fh && handle(fi).object ? handle(fi).object.stat(info) : remote().stat(path, info);
        if (rc)
            return rc;
        *st = describe(info);
        return 0;
    };
    ops.opendir = [](const char *path, fuse_file_info *fi) {
        auto dir = std::make_unique<opened>();
        auto items = remote().opendir(path, dir->object);
        if (!items) return items.error();
        dir->entries = std::move(*items);
        fi->fh = reinterpret_cast<uintptr_t>(dir.release());
        return 0;
    };
    ops.readdir = [](const char *, void *buf, fuse_fill_dir_t fill, off_t offset,
                     fuse_file_info *fi, fuse_readdir_flags flags) {
        if (offset < 0)
            return -EINVAL;
        const auto &items = *handle(fi).entries;
        const auto mode = flags & FUSE_READDIR_PLUS ? FUSE_FILL_DIR_PLUS : fuse_fill_dir_flags{};
        // Each cookie resumes at the next entry in this open directory's snapshot.
        for (size_t i = offset; i < items.size() + 2; ++i) {
            if (i < 2) {
                if (fill(buf, i ? ".." : ".", nullptr, i + 1, {}))
                    break;
                continue;
            }
            const auto &item = items[i - 2];
            auto st = describe(item.info);
            if (fill(buf, item.name.c_str(), &st, i + 1, mode))
                break;
        }
        return 0;
    };
    ops.releasedir = ops.release = [](const char *, fuse_file_info *fi) { return release(fi); };
    ops.open = [](const char *path, fuse_file_info *fi) {
        int flags = fi->flags & (O_ACCMODE | O_TRUNC | O_APPEND);
        return open_file(path, fi, flags, 0);
    };
    ops.read = [](const char *, char *out, size_t size, off_t offset, fuse_file_info *fi) {
        return handle(fi).object.read(offset, out, size);
    };
    char name[] = "ssho-mount", ro[] = "-oro";
    char rw[] = "-orw";
    if (mount.read_write())
        enable_writes(ops);
    char *args[] = {name, mount.read_write() ? rw : ro, nullptr};
    fuse_args options = FUSE_ARGS_INIT(2, args);
    fuse_mount_state state{mount, lifetime};
    box<fuse, decltype(&fuse_destroy)> fs(fuse_new(&options, &ops, sizeof ops, &state), fuse_destroy);
    fuse_opt_free_args(&options);
    if (!fs || fuse_mount(fs.get(), lifetime.destination.c_str()) != 0)
        return 1;
    // fuse_main folds a requested SIGTERM and real loop errors into the same exit code.
    auto session = fuse_get_session(fs.get());
    int result = 1;
    if (fuse_set_signal_handlers(session) == 0) {
        fuse_loop_config loop{.max_idle_threads = 10};
        result = fuse_loop_mt(fs.get(), &loop);
        state.monitor.request_stop();
        if (state.monitor.joinable())
            state.monitor.join();
        fuse_remove_signal_handlers(session);
    }
    fuse_unmount(fs.get());
    return result == 0 || result == SIGTERM ? 0 : 1;
}
} // namespace ssho
