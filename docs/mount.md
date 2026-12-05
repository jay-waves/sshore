# SFTP mount implementation

## Path selection and startup

- In a mount source, `HOST:` selects the remote home. An empty mountpoint
  path selects an automatic location on the receiving machine.
- A local source and an SSH destination mount the local directory on the
  SSH host. The initiating account owns the task and serves the selected
  directory over the outbound SSH connection. Stop the task on the initiating
  machine. The receiving machine needs the native filesystem driver.
- Windows drive-letter mounts use the last component of the resolved remote directory.
  For example, `/srv/projects/work` mounts as `\\ssho\work`. Share names use lowercase.
  Concurrent mounts with the same name use the first free name from `work`, `work-2`,
  `work-3`, and so on.
- Startup resolves the remote root and checks that it is a directory. Windows shares
  (including WSL and Windows-mounted NFS paths) must be accessible to the SSH account.
  Capacity reports, notifications and atomic replacement depend on the provider.
  See [SFTP path handling](sftp.md#paths).
- Direct and approved mounts negotiate [SFTP compression](network.md#transparent-compression)
  during startup. File operations and change notifications share that stream.
- Mounts run in the background. The account daemon owns the task, and one isolated worker
  owns the SSH connection and native mount.
  The credential broker handles SSH prompts. The worker reports readiness and
  the CLI commits startup with the daemon. Losing the CLI before commit cancels
  startup, including during authentication.
- Use `ssho kill TASK` to unmount. A busy unmount can be retried after files are
  closed. If the worker stops responding during shutdown, the daemon terminates
  that worker.
- With experimental `--live-on`, a direct mount on the client connects immediately.
  SSH disconnect and `ssho kill TASK` leave the native directory or drive letter
  mounted. A later filesystem request reconnects without interactive prompts.
  Open files belong to the connection that opened them. Reopen a file after
  disconnect. The entry lasts until unmount or account daemon shutdown.
- For an approved mount, the authorized directory becomes the navigation root and the host
  enforces the requested read-only mode. The mount can outlive the shell that requested it.
  Remote symlinks resolve with the SSH account’s
  filesystem permissions. See [approved routes](network.md#approved-resources).

## Use a host home from local shells

`ssho use HOST` mounts the remote home at the local ssho data directory's
`n/HOST` path (`%LOCALAPPDATA%\ssho\n\HOST` on Windows). Later local managed
shells receive `HOST_HOME` and `HOST` variables pointing there. The mount stays
active until stopped with `ssho kill`.

## Start a shell or run a command from a mounted directory

If `~/pi` mounts `pi:/srv/app`, then `ssho sh ~/pi/src:` opens a shell in
`/srv/app/src` on `pi`. Use `ssho sh ~/pi: -- pwd` to run a command at the mount root.
The trailing colon selects a directory in an active SSHore mount on the invoking machine.
After `cd ~/pi/src`, run `ssho sh .: -- exec make` to build in `/srv/app/src` on `pi`.
An unmounted directory gives an error.

The client opens a new SSH connection using the mount’s route. Remote programs run with
the SSH account’s permissions, including when the filesystem mount is read-only.

See [mount startup and path selection](../cmd/sshore/mount.go),
[mount lifecycle](../internal/files/mountfs/mount.go) and [SSH topology](network.md).

## File data caching

Linux FUSE opens use the kernel page cache and read-ahead by default. Reopening a file
invalidates cached data. An application reading a file that changes remotely can request
`O_DIRECT` on that open to bypass the page cache. The mount returns zero FUSE open flags,
so it does not force `FOPEN_DIRECT_IO` on every handle. See the
[FUSE open path](../internal/files/mountfs/fuse_unix.go).

## Directory and metadata caches

- The mount caches immutable directory snapshots for the authenticated connection.
  Concurrent reads of the same key share a request, and open directory handles
  advance through their own snapshot.
- Current lifetimes are five seconds for directory listings, one second for
  file metadata and two seconds for capacity results. The cache has entry and
  byte budgets. Wire limits on directory replies apply independently of cache
  admission. An oversized reply fails rather than returning a partial listing.
- FUSE lookup and WinFsp path queries reuse the same short-lived attributes from a directory
  listing for regular files and directories. Symlinks and incomplete entries use the appropriate
  remote query for the link or its target. Open-file attributes keep their handle identity.
- A bounded prefetch follows likely child directories using visit history. The worker loads
  history from bbolt at startup and merges its visits in one transaction at unmount.
  Directory listings and file metadata live in the connection cache. Each
  operation checks permissions and file identity.

See [cache keys and budgets](../internal/files/mountfs/cache.go),
[directory prefetch](../internal/files/mountfs/prefetch.go) and
[SFTP response limits](../sftp/packetstream/stream.go).

## File and directory deletion

The mount sends one standard SFTP v3 request for each deletion, `REMOVE` for a file
and `RMDIR` for an empty directory. The remote agent delegates to `localfs`, which
uses separate native operations on Linux and Windows. See the
[deletion integration example](../tests/integration/mount_remove_test.go).

## Request scheduling during bulk transfers

Directory browsing and small file reads share the SFTP data stream with bulk transfers.

Each mount reserves request slots for metadata and small reads. Larger reads and writes
use a separate window. The [file transfer settings](../internal/files/sftp.go) define both
windows, the small-read cutoff, FUSE read-ahead and the SFTP payload size.
When both queues have a free slot and a request ready, the sender alternates
between them. Requests in each queue are sent in arrival order. A bulk transfer
may occupy its entire window while directory and attribute queries still have
room to send. Sustained browsing also leaves send opportunities for bulk I/O.

The scheduler bounds how many bulk requests can get ahead on the data stream.
Already-sent packets can still delay a response. A large directory listing,
network stalls, and slow remote storage can also affect response times. The small-read
cutoff applies to the SFTP read request size. A filesystem may request more bytes
than the application reads.

By default, a request waiting for a send slot can time out after 60 seconds. A
request that times out in this queue is removed before dispatch. Once dispatch
reaches the SFTP transport, the request has its own timeout. A transport timeout
closes the mount connection, and writes are never replayed. See
[`ssho mount --help`](../cmd/sshore/cli_schema.go) for timeout settings.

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

See [notification client](../internal/files/mountfs/notify.go),
[remote watcher](../internal/files/mountfs/watch_host.go)
and [OpenSSH mount examples](../tests/integration/openssh_linux_test.go).

When changing startup, verify that an abandoned worker releases its connection and any
mountpoint. When changing caching, exercise both an external update and a local rename.
`mount --stats` reports wire requests and cache counters for checking the cost of a change.
See the [SFTP benchmarks](../tests/benchmarks/sftp_test.go).
