# SFTP import filesystem

## Import paths and startup

Use `ssho mount SOURCE [TARGET]`. Exactly one endpoint must be `local`. Omitting the
target selects `local`, so exporting a local source always requires an explicit SSH host.

- `ssho mount HOST[:REMOTE-PATH] [local]` mirrors a remote directory below `~/n/<hostname>`
  on Unix. Windows tries free drive letters from Z down to D and uses the SSH-reported
  hostname as the volume label.
- In a managed interactive `pwsh` session, successful imports and WSL path lookups
  change the current directory. Exports leave it unchanged. Use `ssho.exe mount` to
  stay in the current directory, or start the shell with `--no-profile` to skip integration.
- The namespace uses the SSH-reported hostname, not the SSH config alias. For example,
  remote `/srv/app` appears at `~/n/<hostname>/srv/app`; Windows `C:/ProgramData`
  appears at `~/n/<hostname>/c/ProgramData`. A Windows client mounting the
  whole host sees the same directories under its assigned drive, such as `Z:\c\ProgramData`.
- The SSH-reported hostname names the namespace. A broader root stops existing child
  mounts; a child root is refused while its parent is mounted. A hostname collision fails.
- `ssho mount local HOST` exports the client's home under `~/n/<client-hostname>` on the host.
  Use `ssho mount local:/srv/app HOST` or `ssho mount local:C:/src HOST` to export an absolute
  directory instead. The selected directory becomes the root of the writable export.
- Home exports omit `~/n` and `~/.ssho`. Exports cannot start inside either directory or
  above the home directory.
- The account daemon owns the SFTP task; its worker owns the SSH connection
  and native filesystem. Stop a mount with `ssho kill ID`.
- Local SFTP imports use FUSE on Linux, WinFsp on Windows, or macFUSE on
  experimental macOS builds. On Windows, the [native DLL](../native/mount_windows.cpp) creates
  the volume, tracks file identities across renames and permits concurrent reads per handle.
  The [Go dispatcher](../internal/mnt/sftp/dispatch_windows.go) calls SFTP and batches directory
  entries for WinFsp. Unmount stops dispatch before releasing callbacks and cached handles.
- The [shared backend](../internal/mnt/sftp/attributes.go) combines compatible SFTP updates.
  It sends handle timestamps separately because exports may reject them but allow truncation.
- On Windows, `ssho mount DISTRO[:PATH]` for a registered WSL distribution prints
  its `\\wsl.localhost\DISTRO\...` path directly. It validates that the path is
  a directory and creates no ssho mount task; `~` resolves through the distro's
  default user's home directory.
- Pass that UNC path directly to `ssho sh` to start a WSL shell in the directory;
  a trailing colon is optional. The shell task uses the UNC directory as its
  startup working directory.
- Startup resolves the remote root and checks that it is a directory. Windows shares
  (including WSL and Windows-mounted NFS paths) must be accessible to the SSH account.
  Capacity reports, notifications and atomic replacement depend on the provider.
  See [SFTP path handling](sftp.md#paths).
- Direct imports negotiate [SFTP compression](network.md#transparent-compression)
  during startup. File operations and change notifications share that stream.
- The credential broker handles SSH prompts. A worker reports readiness and
  the CLI commits startup with the daemon. Losing the CLI before commit cancels
  startup, including during authentication.
- Remote symlinks resolve with the SSH account's filesystem permissions.

## Mirror a host filesystem into local shells

`ssho mount HOST` mirrors the remote filesystem root at `~/n/<hostname>` on Unix
or at the assigned drive root on Windows. Later local managed
shells receive `HOST` for the mirror root and `HOST_HOME` for the remote account's home.
The mount stays active until stopped with `ssho kill`.

`REMOTE-PATH` defaults to `/`. For example, `ssho mount pi:/srv/app` appears at
`~/n/<hostname>/srv/app` on Unix and at `Z:\srv\app` if Windows assigns drive Z.
Only the selected subtree is mounted. Its ancestors provide navigation to that subtree.
`ssho mount pi:~` mounts only the remote account's home.
Remote access follows that SSH account's ordinary filesystem permissions.

## Start a shell or run a command from a mounted directory

If `ssho mount pi` mirrors `/` at `~/n/<hostname>`, then
`ssho sh ~/n/<hostname>/home/jay/src:` opens a shell in `/home/jay/src` on `pi`.
Use `ssho sh ~/n/<hostname>:` at the imported root.
The trailing colon selects a directory in an active imported SFTP filesystem.
After changing into the imported directory, run `ssho sh .: -- exec make`.
An unmounted directory gives an error.

The client opens a new SSH connection using the mount’s route. Remote programs run with
the SSH account’s permissions, including when the filesystem mount is read-only.

See [mount startup and path selection](../cmd/sshore/mnt.go),
[mount lifecycle](../internal/mnt/sftp/mount.go) and [SSH topology](network.md).

## File data caching

Linux FUSE requests up to 1 MiB per I/O and for read-ahead, subject to kernel limits.
Opens use the kernel page cache and read-ahead by default. Reopening a file
invalidates cached data. An application reading a file that changes remotely can request
`O_DIRECT` on that open to bypass the page cache. The mount returns zero FUSE open flags,
so it does not force `FOPEN_DIRECT_IO` on every handle. See the
[FUSE open path](../internal/mnt/sftp/fuse_unix.go).

## Directory and metadata caches

- The mount caches immutable directory snapshots for the authenticated connection.
  Concurrent reads of the same key share a request, and open directory handles
  advance through their own snapshot.
- Current lifetimes are five seconds for directory listings, one second for
  file metadata and two seconds for capacity results. The cache has entry and
  byte budgets. Wire limits on directory replies apply independently of cache
  admission. An oversized reply fails rather than returning a partial listing.
- Repeated STAT and LSTAT queries cache missing paths separately for up to one second.
  Mount writes and directory change notifications invalidate affected misses.
- FUSE lookup and WinFsp path queries reuse the same short-lived attributes from a directory
  listing for regular files and directories. Symlinks and incomplete entries use the appropriate
  remote query for the link or its target. Open-file attributes keep their handle identity.
- A bounded prefetch follows likely child directories using visit history. The worker loads
  history from bbolt at startup and merges its visits in one transaction at unmount.
  Directory listings and file metadata live in the connection cache. Each
  operation checks permissions and file identity.

See [cache keys and budgets](../internal/mnt/sftp/cache.go),
[directory prefetch](../internal/mnt/sftp/prefetch.go) and
[SFTP response limits](../sftp/packetstream/stream.go).

## File and directory deletion

The mount sends one standard SFTP v3 request for each deletion, `REMOVE` for a file
and `RMDIR` for an empty directory. The remote agent delegates to `localfs`, which
uses separate native operations on Linux and Windows. See the
[deletion integration example](../tests/integration/mount_remove_test.go).

## Request scheduling during bulk transfers

Directory browsing and small file reads share the SFTP data stream with bulk transfers.

Each mount reserves request slots for metadata and small reads. Larger reads and writes
use a separate window. The [file transfer settings](../internal/mnt/sftp.go) define both
windows, the small-read cutoff, FUSE read-ahead and the SFTP payload size.
When both queues have a free slot and a request ready, the sender alternates
between them. Requests in each queue are sent in arrival order. A bulk transfer
may occupy its entire window while directory and attribute queries still have
room to send. Sustained browsing also leaves send opportunities for bulk I/O.

Bulk I/O starts with eight slots. Each window of completed requests doubles the limit
up to 256 (16 MiB of full blocks) while no foreground requests are active.
Metadata or a small read resets the limit to eight without cancelling work.
The mount reserves 32 slots for this foreground traffic.
The server can read eight blocks concurrently. Writes and closes wait for earlier reads.
Already-sent packets can still delay a response. A large directory listing,
network stalls, and slow remote storage can also affect response times. The small-read
cutoff applies to the SFTP read request size. A filesystem may request more bytes
than the application reads.

By default, a request waiting for a send slot can time out after 60 seconds. A
request that times out in this queue is removed before dispatch. Once dispatch
reaches the SFTP transport, the request has its own timeout. A transport timeout
closes the mount connection, and writes are never replayed.

## Benchmarks

Run on Windows or Linux with the repository's Go toolchain:

```sh
go run ./scripts go test ./tests/benchmarks -run '^$' -bench '^BenchmarkMountResponsiveness$' -benchtime=20x
```

The benchmark runs the SFTP client and mount agent over local TCP. Thirty-two workers issue
128 KiB reads while the foreground lists a directory, reads a short file, registers a watch,
or waits for notification of a host-side change. The carrier pauses for
2 ms per 64 KiB of bulk frames to keep the connection busy. Both modes use the
same carrier. The shared request window provides the unscheduled baseline and
the reserved request windows use the mount scheduler. The output reports
foreground P95 latency in milliseconds and the carrier's rate for large frames
in MiB/s.

Use these figures to compare changes under the same load. End-to-end
filesystem and SSH performance also depends on the platform, caching, network,
server, and workload.

The SFTP guard inspects responses in the decoder's buffer. On writes, the
transport receives the header and original file payload as separate slices.
Request accounting and directory response budgets apply on both paths.
Measure the cost of processing a 64 KiB frame in memory with:

```sh
go run ./scripts go test ./tests/benchmarks -run '^$' -bench '^BenchmarkMountWireDataFrame$'
```

## Change notification and teardown

- The remote agent negotiates [directory watches](sftp.md#directory-watches) and
  coalesces changes. Notifications invalidate cached paths and metadata. If
  the extension or a directory watch is unavailable, the next lookup after cache
  expiry fetches fresh data.
- Local mutations invalidate affected paths and parent listings. A rename
  includes both endpoints. Aliases and existing open snapshots can retain
  older observations. A notification remains advisory and grants no authority.
- An in-flight SFTP request timeout closes the transport.
  The optional startup timeout covers authentication and native mount creation.
  The remote result of a timed-out write can be unknown, so writes are never
  replayed. Graceful unmount attempts to release the filesystem while the
  transport is live. A busy mount stays connected for retry after a user stop request.
  If the daemon control pipe closes or the worker receives SIGTERM, startup is canceled.
  An active mount attempts graceful unmount before disconnecting, even if it is busy.

See [notification client](../internal/mnt/sftp/notify.go),
[remote watcher](../internal/mnt/sftp/watch_host.go)
and [OpenSSH mount examples](../tests/integration/openssh_linux_test.go).

When changing startup, verify that an abandoned worker releases its connection and any
mountpoint. When changing caching, exercise both an external update and a local rename.
`mount --stats` reports wire requests and cache counters for checking the cost of a change.
See the [SFTP benchmarks](../tests/benchmarks/sftp_test.go).
