#define FUSE_USE_VERSION 35
#include <fuse_lowlevel.h>
#include <stdlib.h>

// Native directory handles use the high bit. Go allocates file handles.
#define DIRECTORY_HANDLE (1ULL << 63)

enum operation {
    LOOKUP,
    ATTR,
    SETATTR,
    LINK_TARGET,
    OPEN,
    CREATE,
    READ,
    WRITE,
    SYNC,
    RELEASE,
    OPENDIR,
    MKDIR,
    UNLINK,
    RMDIR,
    RENAME,
    SPACE
};

typedef struct {
    enum operation op;
    fuse_req_t req;
    fuse_ino_t ino, dest;
    char *name, *other, *data;
    uint64_t fh;
    int flags;
    mode_t mode;
    off_t off;
    size_t size;
    struct stat attr;
} request;

#ifdef __cplusplus
extern "C" {
#endif
typedef struct mount_state mount_state;
mount_state *new_state(uintptr_t id);
void delete_state(mount_state *state);
uintptr_t go_mount(fuse_req_t req);
char *node_path(mount_state *state, fuse_ino_t ino);
fuse_ino_t remember(mount_state *state, fuse_ino_t parent, const char *name, size_t size);
void drop_lookup(mount_state *s, fuse_ino_t ino, uint64_t count);
void forget_one(fuse_req_t req, fuse_ino_t ino, uint64_t count);
void forget_many(fuse_req_t req, size_t count, struct fuse_forget_data *items);
void move_node(mount_state *state, fuse_ino_t parent, const char *name, size_t size,
               fuse_ino_t dest, const char *other, size_t length);
struct fuse_session *start_session(mount_state *state, char *point, int ro);
int opened(fuse_req_t req, uint64_t fh, int direct, struct fuse_entry_param *entry);

typedef struct {
    size_t name_offset;
    mode_t mode;
} directory_entry;

void open_directory(fuse_req_t req, const directory_entry *entries, size_t count, const char *names,
                    size_t length);
void read_directory(fuse_req_t req, fuse_ino_t ino, size_t size, off_t off,
                    struct fuse_file_info *fi);
void release_directory(fuse_req_t req, fuse_ino_t ino, struct fuse_file_info *fi);
#ifdef __cplusplus
}
#endif
