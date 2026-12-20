# Linux mount adapter

The [native mount target](../cmake/components/mount.cmake) links libfuse3 directly.
[Callbacks](../mount/mount_linux.cpp) use libfuse high-level paths and private session data.
libfuse owns inode lookup and forget bookkeeping.

Each OPENDIR takes a snapshot. READDIR and READDIRPLUS use the next entry index as the
cookie, including the two dot entries. A full buffer leaves the next entry for the following
call. RELEASEDIR frees the snapshot. File handles hold libssh files until RELEASE.

Writable mounts use direct I/O and zero kernel metadata timeouts. Truncation of an open file
uses FSETSTAT. See [worker options and limits](native-mount.md).
