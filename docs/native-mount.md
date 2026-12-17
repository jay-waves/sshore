# Native SFTP mount worker

The native presets build and install `ssho-mount` and `ssho-fs-server` together.
Linux requires fuse3 development files and fusermount3. With READDIRPLUS, the worker returns
attributes from the SFTP directory listing directly to FUSE.
On Windows, rebuild ssho-native alongside the worker. The worker uses the DLL's
`ssho_fsp_client_slot` export to keep SFTP state in each WinFsp file context.
CMake fetches [pinned dependencies](../native/cmake/MountDependencies.cmake) for caching.

Run the worker directly. The public mount command still uses Go.
The native worker **allows writes, replacement and deletion by default** on both platforms.
Pass `--read-only` to disable changes and enable the read and attribute caches.

```
ssho-mount --ssh-host host --ssh-port 22 --user alice --known-hosts known_hosts \
  --auth publickey --identity-file id_ecdsa --secret-stdin \
  --remote-root /srv/files --mount-point /mnt/files
```

Supply one passphrase line on stdin, empty for an unencrypted key. On Windows use a drive
letter like X: and keep stdin open until unmount. On Linux use fusermount3 -u /mnt/files.

The worker shares SSH setup with tunnel and opens the standard SFTP subsystem directly.
It requires a trusted remote tree. The root is a path prefix, not a security boundary.
Only regular files and directories are supported. Use stable data for cache testing.

## Filesystem callbacks

The [FUSE adapter](../native/mount_linux.cpp) uses direct I/O for writable mounts. Both
adapters bypass the worker caches in this mode. The [WinFsp adapter](../native/mount_client_windows.cpp)
uses open handles for data and size queries, including after a rename.
Space queries use the server's statvfs extension. Sync requires fsync@openssh.com.

libssh selects POSIX replacement when the server offers posix-rename@openssh.com.
A conflicting rename mode returns unsupported. The worker never deletes the destination
as a separate step. Truncation uses a path because libssh lacks handle-based SETSTAT.
Linux rejects handle-only truncation. On Windows, avoid concurrent external path replacement
during resize. Timestamp and permission changes are still unsupported.

## Native SFTP requests

Both workers use [libssh](../native/cmake/Libssh.cmake). Windows uses Mbed TLS with an
[SRW lock adapter](../native/mbedtls/threads_windows.c). Linux uses OpenSSL.

The [read coroutine](../native/mount_sftp.cpp) submits up to eight 64 KiB blocks per batch.
It respects smaller server limits, drains speculative replies after short reads and waits
for socket readiness on SSH_AGAIN. A session serves one batch at a time. Queued metadata
operations and reads up to 4 KiB take priority between batches. Writes yield after each acknowledgement.
Metadata calls are synchronous.

Directory entries populate the [attribute cache](../native/mount_cache.hpp). A dense hash
table indexes paths and a list tracks usage. At capacity, each new path evicts the least
recently used entry. The cache holds 1,024 paths of up to 4,096 bytes each. Both positive
and missing entries expire one second after insertion or refresh. Hits preserve the deadline.

The mount caches one 4–128 KiB read per session, scoped to its open handle. It encodes
[Snappy frames](../native/snappy_frame.cpp) with 64 KiB chunks and masked CRC32C.
A failed checksum discards the window and triggers a fresh read. The standard SFTP subsystem
carries ordinary SFTP packets. Wire compression still requires the Go worker's negotiation.

## Test without mounting

Build the probe from a configured tree, then run the [integration scenario](../tests/integration/mount_native_test.go)
from the repository root. The probe uses the worker's SSH and SFTP code with a local Go server.
It checks overlapping reads, EOF, seeking, metadata request counts, LRU eviction, expiry
and Snappy interoperability with Go in both directions. A second scenario checks creation,
multi-request writes, overwrite visibility, sync, truncation, rename and directory cleanup.

```sh
cmake --build dist/native-linux-x64 --target ssho-sftp-probe
SSHO_SFTP_PROBE="$PWD/dist/native-linux-x64/ssho-sftp-probe" \
  go run ./scripts go test -tags integration ./tests/integration -run '^TestNativeMount'
```

On Windows use the windows-x64 build directory and the .exe suffix.

## Experimental LLFIO v2 file server

[Dependencies](../native/cmake/Llfio.cmake) are pinned. The Go daemon and public CLI still use the Go server.

`ssho-fs-server TRUSTED_ROOT [--read-only]` accepts one SFTP v3 session over binary stdio.
The caller supplies authentication and transport. Run it only on a trusted test tree.
Paths are relative to a directory handle. A leading slash refers to that directory.
Parent components are rejected, but symlinks and reparse points can lead outside the tree.
The server allows writes by default. New files use account defaults with umask 0077 on Linux.
The server supports STAT, LSTAT, REALPATH, MKDIR, size-only SETSTAT, REMOVE and RMDIR.
Standard RENAME requires an absent destination. The posix-rename extension allows replacement
subject to OS constraints. Arbitrary creation permissions and append remain unsupported.

OPENDIR creates an independent OS cursor. READDIR returns batches with attributes from
Windows directory records or Linux `fstatat` relative to the open directory. Enumeration
skips links and does not promise a snapshot. CLOSE releases the cursor.
The optional `open-at@jay-waves.github.io` version 1 extension takes two SFTP strings,
the directory handle and a child path. It opens for reading and returns the same handle
and attributes as open-stat. A rename of the parent does not redirect the lookup.

The [server](../native/mount_server.cpp) owns one table of at most 1,024 open files per
session. Requests execute in order. The existing open-stat extension returns attributes
from the opened handle in one reply. Subsequent reads, writes, FSTAT, size changes and
sync use that handle even when the path is replaced. Create with truncation opens and then
truncates the same handle. These two steps are visible to other processes.

Run the [Go client scenarios](../tests/integration/mount_server_test.go) from the repository root.

```sh
SSHO_FS_SERVER="$PWD/dist/native-linux-x64/ssho-fs-server" \
  go run ./scripts go test -tags integration ./tests/integration -run '^TestNativeFileServer'
```

## Porting the pkg/sftp changes

The import at 72d8b01 matches upstream fe15ddfa6558 for the module files.
The [temporary patch](../scripts/patches/sftp.patch) contains the delta for legacy consumers.

| Commits | Native disposition |
| --- | --- |
| 5c53bc9 | Keep handle metadata and disconnect cleanup through LLFIO and RAII. |
| 40f34f1, 4d4e659 | Session admission exists. Packet metrics and working directory mapping remain open. |
| 3508b2f, c3fc8f8 | REMOVE and RMDIR use typed OS calls on the server. |
| 43a2e5f | Defer negotiated EOF and directory end markers until both endpoints support them. |
| 321fb76 | Server supports realpath-stat. The libssh client probes the root with LSTAT. |
| 5d3f046 | LLFIO and OS path operations replace localfs. |
| 6ad729e | Go extension organization requires no port. |
| 5555227 | WRITE borrows a view into the request packet until the write completes. |
| a0fac57 | READDIR emits attributes directly. |
| 8a503e9 | Server supports open-stat. The libssh client still needs combined open support. |
| b17ece4 | Keep stdio framing. libssh owns subsystem packet boundaries. |
| bc08a41 | Defer directory subscriptions and unsolicited cache invalidations. |
| de176f4 | Defer checksum comparison until recursive copy uses the native transport. |
| 4938b9f | Preserve drive and UNC mapping when adding host-root mirroring. |
| 3016a06, 9e3c26c | Stop submitting reads when foreground work queues. Keep the eight-block cap. |
| 0ff5162 | Path and handle truncation work. Combined time and mode updates remain open. |
