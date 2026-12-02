# SFTP mount implementation

## Path selection and startup

- `HOST:` uses the remote home and `:` allocates a local mountpoint.
- Windows drive-letter mounts use the last component of the resolved remote directory.
  For example, `/srv/projects/work` mounts as `\\sshore\work`. Share names use lowercase.
  Concurrent mounts with the same name use the first free name from `work`, `work-2`,
  `work-3`, and so on.
- Windows hosts accept local paths and UNC paths such as `\\nas\share` and
  `\\wsl$\Ubuntu\home`. NFS paths exposed by Windows use the same path handling.
  Access depends on what the remote SSH session can open.
  Capacity reports, change notifications and atomic replacement depend on the provider.
- The agent can return the selected root's canonical path and attributes in one SFTP request,
  following
  [the v6 draft's REALPATH with STAT](https://datatracker.ietf.org/doc/html/draft-ietf-secsh-filexfer-13#section-8.9).
  The client verifies that the root is a directory. Without the extension it
  sends separate REALPATH and STAT requests.
- Direct and approved mounts enable Snappy on the SFTP data stream by default.
  The peers confirm the codec during startup. Each direction uses independent blocks up to
  64 KiB and sends incompressible blocks verbatim. Use `--no-compress` for plain SFTP.
  The watch stream carries its own messages.
- Mounts run in the background. The account daemon owns the task, and one isolated worker
  owns the SSH connection and native mount.
  The credential broker handles SSH prompts. The worker reports readiness and
  the CLI commits startup with the daemon. Losing the CLI before commit cancels
  startup, including during authentication.
- Use `sshore kill TASK` to unmount. A busy unmount can be retried after files are
  closed. If the worker stops responding during shutdown, the daemon terminates
  that worker.
- Direct mounts start one SSH exec channel. An `::` request first goes through
  [local approval](approval.md).
  The approved route binds the remote directory and access mode to the original
  detached shell. The resulting resource owns its connection and can outlive that shell.
  Both routes carry data and notifications in separate `StreamMux` streams. The
  data handshake validates the version and approval before starting SFTP. An approved read-only
  mount also sets the host filesystem handler to read-only. The selected directory is the mount’s
  navigation root. Remote symlinks are resolved with the SSH account’s filesystem permissions.

See [mount startup and path selection](../cmd/sshore/mount.go),
[mount lifecycle](../internal/files/mountfs/mount.go) and [SSH topology](network.md).

Linux uses its page cache and read-ahead for ordinary file reads. An application that needs
to observe in-place remote writes immediately can open that file with `O_DIRECT`.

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

## File and directory end markers

Both mount peers opt in to end markers during the SFTP v3 handshake. The agent can
attach EOF to the last block of file data and EOL to the last batch of directory
entries. Each marker saves a request to confirm the end. File EOF applies to that
read only, so a later read on the same handle can see appended data. Unnegotiated
sessions use ordinary v3 replies.

The extension follows the optional fields in the SFTP v6 draft's
[data response §9.3](https://datatracker.ietf.org/doc/html/draft-ietf-secsh-filexfer-13#section-9.3)
and [name response §9.4](https://datatracker.ietf.org/doc/html/draft-ietf-secsh-filexfer-13#section-9.4).

## Request scheduling during bulk transfers

Directory browsing and small file reads share the SFTP data stream with bulk transfers.

Each mount reserves request slots for metadata and small reads. Larger reads and writes
use a separate window. The [file transfer settings](../internal/files/sftp.go) define both
windows, the small-read cutoff, FUSE read-ahead and the SFTP payload size for copy and mount.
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
[`sshore mount --help`](../cmd/sshore/cli_schema.go) for timeout settings.

## Benchmarks

Run on Windows or Linux with the repository's Go toolchain:

```sh
go run ./scripts go test ./tests/benchmarks -run '^$' -bench '^BenchmarkMountResponsiveness$' -benchtime=20x
```

The benchmark uses the real SFTP client and mount agent through `StreamMux` on
a local TCP connection. Thirty-two workers issue 128 KiB reads while the
foreground lists a directory, opens and reads a short file, or waits for a
directory watch acknowledgment on the second stream. The carrier pauses for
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

- The remote agent watches requested directories on the notification stream and
  coalesces changes. Notifications invalidate cached paths and metadata. If
  notifications are unavailable or the stream fails, the next lookup after cache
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
[remote watcher](../internal/files/mountfs/agent.go)
and [OpenSSH mount examples](../tests/integration/openssh_linux_test.go).

When changing startup, verify that an abandoned worker releases its connection and any
mountpoint. When changing caching, exercise both an external update and a local rename.
`mount --stats` reports wire requests and cache counters for checking the cost of a change.
See the [SFTP benchmarks](../tests/benchmarks/sftp_test.go).
