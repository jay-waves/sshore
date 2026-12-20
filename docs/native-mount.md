# Native SFTP mount worker

The native presets build and install `ssho-mount` and `ssho-export` together.
Linux requires fuse3 development files and fusermount3. With READDIRPLUS, the worker returns
attributes from the SFTP directory listing directly to FUSE.
On Windows, rebuild ssho-fsp alongside the worker. The worker uses the DLL's
`ssho_fsp_client_slot` export to keep SFTP state in each WinFsp file context.
CMake fetches [pinned dependencies](../cmake/MountDependencies.cmake) for caching.

The [account daemon](../cmd/sshore/mnt.go) starts the native process directly.
The native worker **allows writes, replacement and deletion by default** on both platforms.
Pass `--read-only` to disable changes and enable the read and attribute caches.

```
ssho-mount --ssh-host host --ssh-port 22 --user alice --known-hosts known_hosts \
  --auth publickey --identity-file id_ecdsa --secret-stdin \
  --remote-root /srv/files --mount-point /mnt/files
```

Supply one passphrase line on stdin, empty for an unencrypted key. On Windows use a drive
letter like X: and keep stdin open until unmount.

[Windows root selection](../mount/windows_root.hpp) accepts drive paths, UNC shares and WSL
shares. It maps extended drive and UNC prefixes to the same wire paths. Only root selection
accepts volume names. File operations remain confined to the selected export.

On Windows, pass `--mirror` to expose only the selected subtree below synthetic parents.
For Windows exports, `/C:/Work` appears at `X:\c\Work` and `/unc/nas/share` at
`X:\unc\nas\share`. Windows parent names match without case. Other hosts use exact
matching. Synthetic parents and the selected root cannot be renamed or deleted. On Linux use fusermount3 -u /mnt/files.

Direct mounts require a matching `ssho-export` on the remote SSH command PATH.
The worker executes `ssho-export` and sends the access mode and UTF-8 root in SFTP INIT.
The export opens the root and returns
host, platform, home and resolved root in VERSION. Requests use export-relative paths.
Reconnect checks the same identity before resuming. Use a trusted remote tree.
Only regular files and directories are supported. Use stable data for cache testing.

## Filesystem callbacks

The [FUSE adapter](../mount/mount_linux.cpp) uses direct I/O for writable mounts. Both
adapters bypass the worker caches in this mode. The [WinFsp adapter](../mount/mount_client_windows.cpp)
uses open handles for data and size queries, including after a rename.
The [libssh extension patch](../cmake/patches/libssh-sftp.patch) reuses the request table for
ssho v1 operations. When resolving the mount root, realpath-stat supplies the directory
attributes in the same reply. On read-only mounts, open-stat seeds the handle cache so a
subsequent FSTAT can use the open reply. Each session checks server support independently.
Failed extension requests are never replayed.

Space queries use the server's statvfs extension. Sync requires fsync@openssh.com.

libssh selects POSIX replacement when the server offers posix-rename@openssh.com.
A conflicting rename mode returns unsupported. The worker never deletes the destination
as a separate step. The [libssh patch](../cmake/patches/libssh-sftp.patch) shares
the SETSTAT encoder with FSETSTAT. Both adapters resize open files by binary handle.
Writable exports offer `update-stat@jay-waves.github.io` v1. Its request contains a uint32
[option mask](../mount/mount_protocol.hpp), a path or binary handle string and v3 ATTRS.
The reply contains v3 ATTRS read from the same open object. WinFsp consumes this result
directly for SetBasic and SetSize. Allocation requests can shrink the file without growing it.
An omitted timestamp is preserved by the OS. Read-only toggles retain unrelated mode bits.
Simple updates that need no snapshot use SETSTAT or FSETSTAT with a status reply.
A concurrent rename cannot redirect an update after open. Other processes can still modify
the object between syscalls. An error can follow a partial update and does not trigger retry.

## Native SFTP requests

Both workers use [libssh](../cmake/Libssh.cmake). Windows uses Mbed TLS with an
[SRW lock adapter](../common/mbedtls/threads_windows.c). Linux uses OpenSSL.

The [transfer coroutine](../mount/mount_sftp.cpp) uses separate 2 MiB read and write windows.
A full batch without interactive demand doubles that window up to 16 MiB. Each batch submits at most
256 requests over SSH or 64 over blocking stdio. The export advertises 256 KiB blocks
through `limits@openssh.com`. The client reads these limits once with `sftp_limits`.
Writes of 32 KiB or more borrow the payload until dispatch returns. The stdio transport
flushes once per complete packet. Socket waits share one
30-second batch deadline. Short reads drain speculative replies.
The [scheduler](../mount/mount_scheduler.hpp) keeps FIFO order per class. Metadata and
reads up to 4 KiB reset both windows and stop further bulk submissions. After 32 interactive
calls a waiting bulk operation gets a turn. A rejected write drains outstanding acknowledgements.
A transport failure during a frame stops the session immediately. Neither failure retries the
batch. Later blocks may already have reached disk.
Large listings yield to queued interactive requests between entries.

The [libssh request table](../cmake/patches/libssh-sftp.patch) holds 4096 slots per session.
A reply must match the full ID. Out-of-order replies keep their slots until consumed.
Packets are limited to 1 MiB. Each directory handle admits at most 100,000 entries
and 32 MiB of NAME packets across pages, including entries skipped by the adapter.

The [read-only cache](../mount/mount_cache.hpp) reuses directory attributes and negative
lookups. Attribute entries expire after one second and listings after five seconds.
Concurrent read-only listings share one result, including errors. FUSE and WinFsp consume
immutable snapshots directly, even when the listing exceeds the cache budget.
WinFsp checks directory emptiness only until the first child.
A directory change invalidates the entire subtree and its parent listing, including cached misses.
Read windows belong to the open handle and expire after one second or on close.
See [cache budgets and performance targets](HANDOFF.md#性能对照).

## End markers and directory changes

The [libssh patch](../cmake/patches/libssh-sftp.patch) offers [Snappy](sftp.md) and the following extensions during INIT.
End markers are required. Directory notifications are advisory.

- `end-markers@jay-waves.github.io` appends a true byte to the last DATA or READDIR NAME.
  The server checks the open handle at the file boundary and looks ahead by at most one
  directory page. Empty results still use STATUS EOF. A marker ends one read, so a later
  read can observe an append. The client drains requests already in flight.
- Read-only clients offer `directory-watch@jay-waves.github.io`. Each request names an
  absolute directory and optionally a subscription to replace. The [watcher](../mount/export_watch.cpp)
  uses inotify or ReadDirectoryChangesW on an authorized directory. It coalesces events over
  50 ms. Packet 210 with ID zero names a dirty directory. An empty name invalidates all caches.
- The [client](../mount/mount_watch.cpp) pipelines watch requests with normal work and
  processes notifications in receive order, including before cache hits. A session tracks
  up to 128 directories. Each pending watch stays pinned until its request ID receives STATUS.
  Successful watches renew on demand after 30 seconds. A failed watch
  can retry after one second. Cache fills spanning invalidation are discarded.

## Test without mounting

Build the probe from a configured tree, then run the [integration scenario](../tests/integration/mount_native_test.go)
from the repository root. The probe uses the worker's SSH and SFTP code with a local SSH fixture
that executes the real C++ export.
It checks multiple outstanding READ requests, EOF, seeking and metadata request counts.
A dedicated transfer checks compressed bytes in both directions. Write scenarios cover creation,
multi-request writes, overwrite visibility, sync, truncation, rename and directory cleanup.
[Cache tests](../tests/native/mount_cache.cpp) cover LRU eviction and expiry without a connection.

```sh
cmake --build --preset linux-x64 --target go-workspace ssho-sftp-probe ssho-export
ctest --test-dir target/linux-x64 -R integration-mount --output-on-failure
```

On Windows use the windows-x64 build directory and the .exe suffix.
The [watch fixture](../tests/internal/mountfixture/watch.go) connects the native probe and
export over a pipe. The native workers negotiate compression.
Set `SSHO_SFTP_PROBE` and `SSHO_FS_SERVER`
to the corresponding binaries and run
`GOWORK="$PWD/target/linux-x64/go.work" go test ./tests/benchmarks -run '^$' -bench BenchmarkMountResponsiveness`.
The native watch cases measure a new subscription plus metadata lookup and the delay until
an external change becomes visible. The other cases use the ordinary Go client.

## Reverse export with LLFIO v2

The [daemon](../cmd/sshore/mnt.go) launches the [export](../mount/mount_server.cpp) with
a local root and SSH options. It opens the root before connecting, then executes the fixed
command `ssho-mount`. Both workers must be on the remote SSH command PATH for both directions.
The [export](../mount/mount_server.cpp) returns the source hostname and access mode in VERSION.
Once FUSE or WinFsp is ready, the remote worker reports its mount point over [SFTP](sftp.md).
Closing the local control pipe sends EOF
and the export waits for remote exit. Reverse mounts end on connection loss.
The originating daemon owns the task. Remote daemon registration is pending.

With a local root and no SSH options, `ssho-export` serves the raw stream for probes.
Relative paths start at the selected directory inside the export, defaulting to its root.
Absolute paths start at the export root. The open-at extension always uses its directory handle.
At input EOF, --stats reports request counts, framed SFTP bytes in each direction and errors
by request type on stderr. It excludes negotiation and treats SSH_FX_EOF as normal completion.
The [filesystem layer](../mount/export_fs.hpp) opens paths relative to a directory handle.
Linux uses openat2 with RESOLVE_BENEATH and RESOLVE_NO_SYMLINKS. Windows uses NtCreateFile
with OBJ_DONT_REPARSE. Home exports exclude the top-level n and .ssho entries from lookup
and listing. Verify confinement and rename races on both systems before production use.
The server allows writes by default. New files use account defaults with umask 0077 on Linux.
The server supports STAT, LSTAT, REALPATH, MKDIR, SETSTAT and FSETSTAT (size, mode and timestamps),
statvfs, REMOVE and RMDIR.
Standard RENAME requires an absent destination. The posix-rename extension allows replacement
subject to OS constraints. Append uses the opened handle’s append mode.
Creation permissions use account defaults.

OPENDIR creates an independent OS cursor. READDIR returns batches with attributes from
Windows directory records or Linux `fstatat` relative to the open directory. Enumeration
skips links and does not promise a snapshot. CLOSE releases the cursor.
The optional `match-sha256@jay-waves.github.io` v1 request carries a path and a 32-byte
digest as SFTP strings. The [server](../mount/export_digest.cpp) reads a regular file in
128 KiB blocks and returns one byte indicating equality. It rechecks the open file and
the path before reporting a match. Concurrent writes are not an atomic snapshot.
The client exposes this operation for copy callers. Ordinary mounts do not hash files.

The optional `open-at@jay-waves.github.io` version 1 extension takes two SFTP strings,
the directory handle and a child path. It opens for reading and returns the same handle
and attributes as open-stat. A rename of the parent does not redirect the lookup.

The [server](../mount/mount_server.cpp) owns one table of at most 1,024 open files per
session. Consecutive READs can finish out of order. The [read workers](../mount/export_reads.hpp)
share the stable handle table, use explicit offsets and serialize complete output frames.
There are 4–16 workers per active read pool and at most 256 queued or executing reads.
Every other request drains earlier reads before accessing the table. The OS may serialize
I/O on a single synchronous Windows handle. The open-stat extension returns attributes
from the opened handle in one reply. Subsequent reads, writes, FSTAT, size changes and
sync use that handle even when the path is replaced. Create with truncation opens and then
truncates the same handle. These two steps are visible to other processes.

Run the [Go client scenarios](../tests/integration/mount_server_test.go) from the repository root.

```sh
SSHO_FS_SERVER="$PWD/target/linux-x64/bin/ssho-export" \
  GOWORK="$PWD/target/linux-x64/go.work" go test -tags integration ./tests/integration -run NativeFileServer
```
