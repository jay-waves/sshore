// go:build libfuse && cgo

#include "_cgo_export.h"

#define BASE fuse_req_t r, fuse_ino_t i
#define FI struct fuse_file_info *f
#define NAME const char *n
#define SEND(code, ...)                                                                            \
    dispatchFuse(go_mount(r), (request){.op = code, .req = r, .ino = i, __VA_ARGS__})

static void lookup(BASE, NAME) {
    SEND(LOOKUP, .name = (char *)n);
}
static uint64_t file_handle(FI) {
    return f && !(f->fh & DIRECTORY_HANDLE) ? f->fh : 0;
}
static void getattr_cb(BASE, FI) {
    SEND(ATTR, .fh = file_handle(f));
}
static void setattr_cb(BASE, struct stat *a, int mask, FI) {
    SEND(SETATTR, .fh = file_handle(f), .attr = *a, .flags = mask);
}
static void target(BASE) {
    SEND(LINK_TARGET);
}
static void open_cb(BASE, FI) {
    SEND(OPEN, .flags = f->flags);
}
static void create(BASE, NAME, mode_t m, FI) {
    SEND(CREATE, .name = (char *)n, .mode = m, .flags = f->flags);
}
static void read_cb(BASE, size_t size, off_t off, FI) {
    SEND(READ, .fh = f->fh, .size = size, .off = off);
}
static void write_cb(BASE, const char *buf, size_t size, off_t off, FI) {
    SEND(WRITE, .fh = f->fh, .size = size, .off = off, .data = (char *)buf);
}
static void sync_cb(BASE, int data, FI) {
    SEND(SYNC, .fh = f->fh);
}
static void release(BASE, FI) {
    SEND(RELEASE, .fh = f->fh);
}
static void opendir_cb(BASE, FI) {
    SEND(OPENDIR);
}
static void mkdir_cb(BASE, NAME, mode_t m) {
    SEND(MKDIR, .name = (char *)n, .mode = m);
}
static void unlink_cb(BASE, NAME) {
    SEND(UNLINK, .name = (char *)n);
}
static void rmdir_cb(BASE, NAME) {
    SEND(RMDIR, .name = (char *)n);
}
static void rename_cb(BASE, NAME, fuse_ino_t dest, const char *other, unsigned flags) {
    SEND(RENAME, .name = (char *)n, .dest = dest, .other = (char *)other, .flags = flags);
}
static void space(BASE) {
    SEND(SPACE);
}
static void init(void *data, struct fuse_conn_info *conn) {
    conn->max_background = 48;
}

struct fuse_session *start_session(mount_state *state, char *point, int ro) {
    const struct fuse_lowlevel_ops ops = {
        .init = init,
        .lookup = lookup,
        .forget = forget_one,
        .forget_multi = forget_many,
        .getattr = getattr_cb,
        .setattr = setattr_cb,
        .readlink = target,
        .open = open_cb,
        .create = create,
        .read = read_cb,
        .write = write_cb,
        .fsync = sync_cb,
        .release = release,
        .opendir = opendir_cb,
        .readdir = read_directory,
        .releasedir = release_directory,
        .mkdir = mkdir_cb,
        .unlink = unlink_cb,
        .rmdir = rmdir_cb,
        .rename = rename_cb,
        .statfs = space,
    };
    char *argv[] = {"ssho", "-o", ro ? "fsname=ssho,ro" : "fsname=ssho", NULL};
    struct fuse_args args = FUSE_ARGS_INIT(3, argv);
    struct fuse_session *s = fuse_session_new(&args, &ops, sizeof ops, state);
    fuse_opt_free_args(&args);
    if (s && fuse_session_mount(s, point)) {
        fuse_session_destroy(s);
        return NULL;
    }
    return s;
}

int opened(fuse_req_t req, uint64_t fh, int direct, struct fuse_entry_param *entry) {
    struct fuse_file_info fi = {.fh = fh, .direct_io = direct};
    return entry ? fuse_reply_create(req, entry, &fi) : fuse_reply_open(req, &fi);
}
