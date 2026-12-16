#define FUSE_USE_VERSION 35
#include <fuse3/fuse.h>
#include "mount_sftp.hpp"
#include <cerrno>
#include <unistd.h>

namespace ssho {
static sftp_mount &remote() {
    return *static_cast<sftp_mount *>(fuse_get_context()->private_data);
}

int serve_mount(sftp_mount &mount, std::string point) {
    fuse_operations ops{};
    ops.getattr = [](const char *path, struct stat *st, fuse_file_info *) {
        attrs info{};
        if (int rc = remote().stat(path, info))
            return rc;
        *st = {};
        st->st_mode = LIBSSH2_SFTP_S_ISDIR(info.permissions) ? S_IFDIR | 0555 : S_IFREG | 0444;
        st->st_uid = getuid();
        st->st_gid = getgid();
        st->st_nlink = 1;
        st->st_size = info.filesize;
        st->st_mtime = info.mtime;
        return 0;
    };
    ops.readdir = [](const char *path, void *buf, fuse_fill_dir_t fill, off_t,
                     fuse_file_info *, fuse_readdir_flags) {
        std::vector<entry> items;
        if (int rc = remote().list(path, items))
            return rc;
        fill(buf, ".", nullptr, 0, {});
        fill(buf, "..", nullptr, 0, {});
        for (auto &item : items)
            if (fill(buf, item.name.c_str(), nullptr, 0, {}))
                break;
        return 0;
    };
    ops.open = [](const char *path, fuse_file_info *fi) {
        if ((fi->flags & O_ACCMODE) != O_RDONLY)
            return -EROFS;
        LIBSSH2_SFTP_HANDLE *handle{};
        int rc = remote().open(path, handle);
        fi->fh = reinterpret_cast<uintptr_t>(handle);
        return rc;
    };
    ops.read = [](const char *, char *out, size_t size, off_t offset, fuse_file_info *fi) {
        return remote().read(reinterpret_cast<LIBSSH2_SFTP_HANDLE *>(fi->fh), offset, out, size);
    };
    ops.release = [](const char *, fuse_file_info *fi) {
        remote().close(reinterpret_cast<LIBSSH2_SFTP_HANDLE *>(fi->fh));
        return 0;
    };
    char name[] = "ssho-mount", foreground[] = "-f", single[] = "-s", ro[] = "-oro";
    char *args[] = {name, foreground, single, ro, point.data(), nullptr};
    return fuse_main(5, args, &ops, &mount);
}
} // namespace ssho
