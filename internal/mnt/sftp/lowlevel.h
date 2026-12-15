#define FUSE_USE_VERSION 35
#include <fuse_lowlevel.h>
#include <stdlib.h>

enum operation {
    LOOKUP, FORGET, ATTR, SETATTR, LINK_TARGET, OPEN, CREATE, READ, WRITE,
    SYNC, RELEASE, OPENDIR, READDIR, RELEASEDIR, MKDIR, UNLINK, RMDIR, RENAME, SPACE
};

typedef struct {
    enum operation op;
    fuse_req_t req;
    fuse_ino_t ino, dest;
    char *name, *other, *data;
    uint64_t fh, count;
    int flags;
    mode_t mode;
    off_t off;
    size_t size;
    struct stat attr;
} request;

struct fuse_session *start_session(uintptr_t id, char *point, int ro);
int opened(fuse_req_t req, uint64_t fh, int direct, struct fuse_entry_param *entry);

typedef struct {
    size_t name_offset;
    mode_t mode;
} directory_entry;

void reply_directory(fuse_req_t req, char *buf, size_t size, size_t start,
                     const directory_entry *entries, size_t count, const char *names);
