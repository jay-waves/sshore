#define FUSE_USE_VERSION 35
#include <fuse3/fuse.h>
#include "mount_sftp.hpp"
#include <cerrno>
#include <ctime>
#include <fcntl.h>
#include <iostream>
#include <linux/fs.h>
#include <unistd.h>

namespace ssho {
static sftp_mount &remote() {
    return *static_cast<sftp_mount *>(fuse_get_context()->private_data);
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
    st.st_size = info.filesize;
    st.st_mtime = info.mtime;
    return st;
}

static sftp_file handle(fuse_file_info *fi) {
    return reinterpret_cast<sftp_file>(fi->fh);
}

static int open_file(const char *path, fuse_file_info *fi, int flags, mode_t mode) {
    sftp_file file{};
    if (int rc = remote().open(path, file, flags, mode & 0777))
        return rc;
    fi->fh = reinterpret_cast<uintptr_t>(file);
    return 0;
}

static void enable_writes(fuse_operations &ops) {
    ops.create = [](const char *path, mode_t mode, fuse_file_info *fi) {
        return open_file(path, fi, fi->flags | O_CREAT | O_EXCL, mode);
    };
    ops.write = [](const char *, const char *data, size_t size, off_t offset, fuse_file_info *fi) {
        return remote().write(handle(fi), offset, data, size);
    };
    ops.fsync = [](const char *, int, fuse_file_info *fi) {
        return remote().sync(handle(fi));
    };
    ops.truncate = [](const char *path, off_t size, fuse_file_info *fi) {
        return size < 0 ? -EINVAL : remote().truncate(path, size, fi ? handle(fi) : nullptr);
    };
    ops.chmod = [](const char *path, mode_t mode, fuse_file_info *fi) {
        attribute_update change{};
        change.mode = mode;
        return remote().setattr(path, fi ? handle(fi) : nullptr, change);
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
        return remote().setattr(path, fi ? handle(fi) : nullptr, change);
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

int serve_mount(sftp_mount &mount, str point) {
    fuse_operations ops{};
    ops.init = [](fuse_conn_info *, fuse_config *) -> void * {
        std::cout << "ready" << std::endl;
        return fuse_get_context()->private_data;
    };
    ops.statfs = [](const char *, struct statvfs *st) {
        sftp_statvfs_struct v{};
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
        int rc = fi && fi->fh ? remote().fstat(handle(fi), info) : remote().stat(path, info);
        if (rc)
            return rc;
        *st = describe(info);
        return 0;
    };
    ops.opendir = [](const char *path, fuse_file_info *fi) {
        auto items = std::make_unique<listing>();
        if (int rc = remote().list(path, *items))
            return rc;
        fi->fh = reinterpret_cast<uintptr_t>(items.release());
        return 0;
    };
    ops.readdir = [](const char *, void *buf, fuse_fill_dir_t fill, off_t offset,
                     fuse_file_info *fi, fuse_readdir_flags flags) {
        if (offset < 0)
            return -EINVAL;
        const auto &items = *reinterpret_cast<const listing *>(fi->fh);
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
    ops.releasedir = [](const char *, fuse_file_info *fi) {
        delete reinterpret_cast<listing *>(fi->fh);
        return 0;
    };
    ops.open = [](const char *path, fuse_file_info *fi) {
        int flags = fi->flags & (O_ACCMODE | O_TRUNC | O_APPEND);
        return open_file(path, fi, flags, 0);
    };
    ops.read = [](const char *, char *out, size_t size, off_t offset, fuse_file_info *fi) {
        return remote().read(handle(fi), offset, out, size);
    };
    ops.release = [](const char *, fuse_file_info *fi) {
        remote().close(handle(fi));
        return 0;
    };
    char name[] = "ssho-mount", foreground[] = "-f", ro[] = "-oro";
    char rw[] = "-orw,direct_io,attr_timeout=0,entry_timeout=0,negative_timeout=0";
    if (mount.read_write())
        enable_writes(ops);
    char *args[] = {name, foreground, mount.read_write() ? rw : ro, point.data(), nullptr};
    return fuse_main(4, args, &ops, &mount);
}
} // namespace ssho
