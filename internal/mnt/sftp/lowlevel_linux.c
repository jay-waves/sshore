//go:build libfuse && cgo

#include "_cgo_export.h"

void reply_directory(fuse_req_t req, char *buf, size_t size, size_t start,
                     const directory_entry *entries, size_t count, const char *names) {
    size_t used = 0;
    struct stat attr = {0};
    for (size_t i = start; i < count && used < size; i++) {
        attr.st_mode = entries[i].mode;
        size_t n = fuse_add_direntry(req, buf + used, size - used,
                                     names + entries[i].name_offset, &attr, i + 1);
        if (n > size - used)
            break;
        used += n;
    }
    fuse_reply_buf(req, buf, used);
}

#define BASE fuse_req_t r, fuse_ino_t i
#define FI struct fuse_file_info *f
#define NAME const char *n
#define SEND(code, ...) dispatchFuse((uintptr_t)fuse_req_userdata(r), (request){ \
    .op=code, .req=r, .ino=i, __VA_ARGS__ })

static void lookup(BASE, NAME) { SEND(LOOKUP, .name=(char *)n); }
static void forget(BASE, uint64_t count) { SEND(FORGET, .count=count); }
static void getattr_cb(BASE, FI) { SEND(ATTR, .fh=f ? f->fh : 0); }
static void setattr_cb(BASE, struct stat *a, int mask, FI) {
    SEND(SETATTR, .fh=f ? f->fh : 0, .attr=*a, .flags=mask);
}
static void target(BASE) { SEND(LINK_TARGET); }
static void open_cb(BASE, FI) { SEND(OPEN, .flags=f->flags); }
static void create(BASE, NAME, mode_t m, FI) {
    SEND(CREATE, .name=(char *)n, .mode=m, .flags=f->flags);
}
static void read_cb(BASE, size_t size, off_t off, FI) {
    SEND(READ, .fh=f->fh, .size=size, .off=off);
}
static void write_cb(BASE, const char *buf, size_t size, off_t off, FI) {
    SEND(WRITE, .fh=f->fh, .size=size, .off=off, .data=(char *)buf);
}
static void sync_cb(BASE, int data, FI) { SEND(SYNC, .fh=f->fh); }
static void release(BASE, FI) { SEND(RELEASE, .fh=f->fh); }
static void opendir_cb(BASE, FI) { SEND(OPENDIR); }
static void readdir_cb(BASE, size_t size, off_t off, FI) {
    SEND(READDIR, .fh=f->fh, .size=size, .off=off);
}
static void releasedir_cb(BASE, FI) { SEND(RELEASEDIR, .fh=f->fh); }
static void mkdir_cb(BASE, NAME, mode_t m) { SEND(MKDIR, .name=(char *)n, .mode=m); }
static void unlink_cb(BASE, NAME) { SEND(UNLINK, .name=(char *)n); }
static void rmdir_cb(BASE, NAME) { SEND(RMDIR, .name=(char *)n); }
static void rename_cb(BASE, NAME, fuse_ino_t dest, const char *other, unsigned flags) {
    SEND(RENAME, .name=(char *)n, .dest=dest, .other=(char *)other, .flags=flags);
}
static void space(BASE) { SEND(SPACE); }
static void init(void *data, struct fuse_conn_info *conn) {
    conn->max_background = 48;
}

struct fuse_session *start_session(uintptr_t id, char *point, int ro) {
    const struct fuse_lowlevel_ops ops = {
        .init=init, .lookup=lookup, .forget=forget, .getattr=getattr_cb,
        .setattr=setattr_cb, .readlink=target, .open=open_cb, .create=create,
        .read=read_cb, .write=write_cb, .fsync=sync_cb, .release=release,
        .opendir=opendir_cb, .readdir=readdir_cb, .releasedir=releasedir_cb,
        .mkdir=mkdir_cb, .unlink=unlink_cb, .rmdir=rmdir_cb, .rename=rename_cb,
        .statfs=space,
    };
    char *argv[] = {"ssho", "-o", ro ? "fsname=ssho,ro" : "fsname=ssho", NULL};
    struct fuse_args args = FUSE_ARGS_INIT(3, argv);
    struct fuse_session *s = fuse_session_new(&args, &ops, sizeof ops, (void *)id);
    fuse_opt_free_args(&args);
    if (s && fuse_session_mount(s, point)) {
        fuse_session_destroy(s);
        return NULL;
    }
    return s;
}

int opened(fuse_req_t req, uint64_t fh, int direct, struct fuse_entry_param *entry) {
    struct fuse_file_info fi = {.fh=fh, .direct_io=direct};
    return entry ? fuse_reply_create(req, entry, &fi) : fuse_reply_open(req, &fi);
}
