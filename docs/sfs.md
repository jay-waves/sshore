# shoreFS v9

The [client](../mount/mount_client.cpp) and [exporter](../mount/mount_server.cpp)
use one private RPC stream per volume. Upgrade both workers together. There is no
fallback to an SSH file transfer subsystem.

| Direction | Local SSH initiator | Remote command |
| --- | --- | --- |
| Import | `ssho-mount` | `ssho-export` |
| Managed reverse export | `ssho-export` | `ssho dial --stdio` with `mount` |

Both directions use one wolfSSH exec channel. For a managed reverse export, the exporter
first forwards one length-prefixed task record. The [remote service](../cmd/ssho/mnt.go)
leases that identity from its account daemon and passes stdin and stdout directly to
`ssho-mount`. An unmanaged export starts `ssho-mount` directly without a task record.

Closing the control pipe interrupts pending I/O.
Once mounted, MOUNTED announces the local path on the same stream.

## Implementation boundaries

- [mount_client](../mount/mount_client.cpp) establishes the session. See
  [mount ownership](mount.md#ownership) for operation modules and teardown.
- [mount_loop](../mount/mount_loop.cpp) owns the client connection, submission,
  deadlines, cancellation and idle WATCH listener. Both endpoints use the buffered
  input adapter in [mount_io](../mount/mount_io.hpp).
- [sfs_client](../mount/sfs_client.hpp) multiplexes tags on a stream.
  [sfs_codec](../mount/sfs_codec.hpp) builds and decodes messages using [sfs](../mount/sfs.hpp).
- [export_main](../mount/export_main.cpp) starts the exporter.
  [mount_server](../mount/mount_server.cpp) schedules work and dispatches frames.
  [sfs_session](../mount/sfs_session.hpp) applies operations to the export tree and fid table.

## Serving requests

The [v9 schema](../mount/sfs.hpp) defines typed aggregates and permitted replies.
Boost.PFR walks the same aggregate fields for sizing, encoding and decoding.
The exporter builds its dispatch table at compile time from the argument types of
[filesystem methods](../mount/sfs_session.hpp). The exporter loop orders changes to session
state and schedules filesystem work on the disk pool. OPENAT binds the fid before handing
an optional first read to the same scheduler as READ. OPENAT reports a directory with STATUS 24 so WinFsp can use WALK when
the caller accepts directories. Ordinary file opens need no preliminary GETATTR.
The [export tree](../mount/export_tree.hpp) selects a grant and resolves names under its root.
RENAMEAT requires both names to share a root. Virtual directories represent ancestors of grants.

### References

A tag identifies an exchange. A client-chosen 64-bit fid names one live reference in
that session. A qid identifies the underlying object across opens, hard links and renames.
The exporter derives the 64-bit qid path from the native volume and file number. Its type
marks directories and symlinks. Its 32-bit version folds the modification timestamp and is
only a hint. Watch invalidation and read leases remain authoritative for cache lifetime.

VERSION and ATTACH travel in one batch. ATTACH binds a new root fid. The client selects
the longest matching attachment prefix and sends the relative suffix. Fid zero exposes
synthetic ancestors of grants. The launcher keeps task keys local. CLUNK on a root cancels
its subscriptions and revokes all references derived from that grant.

WALK(base, newfid, names) returns one qid per resolved component. A complete walk also
returns the final attributes. Partial success leaves the destination unchanged. An empty
walk clones a reference. A walked fid can advance in place. Parent traversal follows the
pinned ancestor chain and stops at the attachment boundary. Root fids retain their grants.

OPENAT folds traversal and creation into one request. An empty name reopens a walked
object. Independent opens retain separate rights and can share a read claim by native
identity. GETATTR and SETATTR accept a base fid and a name, with an empty name selecting
the fid itself. GETATTR returns attributes only. READLINK returns the symlink target.
RESOLVE returns a canonical namespace name and its attributes. READDIR returns names
with the same metadata as GETATTR.

LOCK uses nonblocking byte ranges owned by the open fid. Length zero extends to EOF.
Shared and exclusive requests report success or contention. Unlock releases the requested
range. Linux uses OFD locks. Windows uses LockFileEx and requires matching unlock ranges.
Closing the file releases its locks.

### Replies

A unary handler returns a value or OK. A streaming handler returns a request-owned producer.
The RPC writer pulls one bounded frame at a time after the previous write completes.
CHUNK keeps the ID live. END or an error STATUS completes it. READDIR uses the record encoder
for both native and virtual directories. A partial result followed by an error fails the list.
The client routes frames by request ID, including interleaved streams. The exporter drains
a listing before dispatching the next request. READ retains its bounded disk scheduler.
WATCH retains its request ID across exchanges. The client keeps a reader on the mount
executor while watches are enabled. Idle notifications never need a filesystem call to
start a read.

### Subscription lifetime

WATCH(path) arms a native watch before SUBSCRIBED completes the opening batch. Subsequent
CHUNK frames use the original request ID and carry one byte. Zero invalidates that directory.
One resets the cache after a move, deletion or lost events. A terminal error also resets it.
The executor coalesces these signals in flags. The session lease holder applies them before
cache hits and before publishing the results of an exchange.

FLUSH(oldtag) has its own ID. It stops the native wait, lets any in-flight frame finish and
waits for END on the old tag before replying OK. Flushing an already finished tag succeeds.
Renewal and LRU eviction batch FLUSH, WATCH and the dependent operation in order.
Revocation cancels the grant's subscriptions. Session shutdown cancels all remaining waits.

[Linux](../mount/linux/export.cpp) shares a single inotify descriptor per session on epoll.
[Windows](../mount/windows/export.cpp) waits on the OVERLAPPED event through Corosio and drains
cancellation before releasing the buffer.

## Operation mapping

| Family | Requests |
| --- | --- |
| Session | VERSION, ATTACH, FLUSH, CLUNK |
| Namespace | WALK, MKDIR, RENAMEAT, UNLINKAT, READDIR, READLINK |
| Data | OPENAT, READ, WRITE, FSYNC, LOCK |
| Metadata | GETATTR, SETATTR, STATFS |
| Extensions | RESOLVE, MATCH, WATCH, MOUNTED |

Frames use big-endian integers. A 32-bit remaining length precedes the byte opcode,
nonzero 32-bit tag and payload. VERSION negotiates revision 9, a maximum frame size
between 512 KiB and 1 MiB, and feature bits for watches (1), Snappy (2) and leases (4).
ATTACH returns the root qid, access mode, enabled features, host, platform, home and
canonical root as distinct fields. A fixed export takes an empty attachment name and
keeps the access policy selected at launch. Direct imports can attach up to 256 roots.
Both workers must use the same protocol revision.

The [mount entry point](../mount/mount_main.cpp) starts one [Corosio loop](../mount/mount_loop.hpp)
per session before the RPC handshake. The loop drains pending work before releasing the pipes.
On Linux, [descriptor waits](../mount/posix/mount_io.cpp) share epoll with reads, writes and timers.
The monitor assembles scope commands across reads or waits for RPC hangup. Only the codec
reads RPC data. Lease closure cancels outstanding I/O even during the handshake.

### Admission and reply routing

The [session](../mount/mount_session.cpp) drops its metadata lock while ordinary
file, directory and namespace RPCs await replies. The transport schedules tags on
the executor. SSH and pipes share the same concurrent exchange path.
A pending WATCH pins its LRU entry. The executor installs the tag handler and
the calling thread publishes the result under the metadata lock. Attachment
changes still require exclusive access to the namespace.

The stream owns [64 tags](../mount/sfs.hpp) worth of in-flight capacity. A terminal
reply releases one slot. A streaming reply keeps its slot through the final frame.
Depth-limited reads leave one slot for other requests and refill as replies arrive.

The [RPC client](../mount/sfs_client.hpp) serializes writes and lets one reader route
replies by ID. Each batch owns a single-waiter notification. Completing another batch wakes
only its caller. When the reader finishes, it hands the role to the oldest waiting batch
with replies outstanding. A transport or decoding failure wakes all waiting batches.
Registration ends before borrowed callbacks and buffers leave scope.

Create the root task inside the Capy launcher so the frame uses its recycling allocator.
The loop sets one 30-second
deadline per exchange, including all requests in a batch. The idle reader has no deadline.
Partial progress
does not restart it. Each exchange selects a typed SSH or buffered pipe client once.
Only pipe reads use the 512-byte lookahead buffer.
The [RPC writer](../mount/sfs_client.hpp) completes each frame across partial writes.
The [pipe adapter](../mount/mount_io.hpp) submits one descriptor operation at a time.

On Windows, native RPC workers require overlapped pipe handles. The
[launcher](../internal/sys/pipe_windows.go) creates a connected pipe with an overlapped worker
end. For SSH exec, the server must supply matching handles. The
[stdio adapter](../common/windows/stdio_stream.cpp) binds them directly to Corosio IOCP.
A managed exporter consumes credentials and registration before binding its control input.
[Reverse mount](../mount/windows/mount_io.cpp) binds stdin, stdout and the optional lease to
the same IOCP executor. Lease closure cancels pending reads and writes and wakes the monitor.
The monitor checks idle EOF without consuming RPC input. It probes once per 10-second heartbeat
with a lease and once per second without one. Lease closure and I/O failures wake it immediately.

The [operation codes](../mount/sfs.hpp) and [Capy exchange](../mount/sfs_client.hpp)
define the wire format. Strings have a 32-bit byte length. OPENAT sends base fid, new fid,
flags, mode, path and the same range as READ (64-bit offset, 32-bit count). Zero count
requests attributes alone. The client defaults to the first 16 KiB on read-only opens
when caching is available. Both operations cap a read at one 256 KiB block.

OPENAT returns attributes followed by an optional READ payload. A failed first read
leaves the fid open and returns attributes alone. READ errors return STATUS. A successful
read carries a length-prefixed block, a 64-bit revision when leases are negotiated,
and an optional byte of value 1 at EOF. An empty block also signals EOF for a nonzero
request. Zero revision denies caching. A newer revision invalidates all windows.
Grants expire 10 ms from request start. CLUNK releases the fid.

Exporters sharing a Linux network namespace or Windows logon session coordinate
by file identity through an abstract Unix socket or named event. One exporter
can grant read leases. A competing writer signals revocation and acknowledges
the mutation without waiting for outstanding grants to expire. Other sessions may
reuse older bytes until expiry. Revocation lasts until the owner closes its handles.
Read-only and writable mounts participate equally. External writers and separate hosts do not.
There is no write-back or distributed exclusive write lease.

In both modes, consecutive reads of at least 4 KiB on the same handle can double
the request size up to one 256 KiB transfer block. A stream that consumes a full prefetch
within the first quarter of its lease can quadruple the next request up to the same cap.
The first miss requests the caller's size. Larger requests retain their normal batching. The
[file handle](../mount/mount_file.cpp) returns only the requested prefix and moves
the buffer into the cache if no invalidation occurred during the transfer.
Without an inline block the first read records only position and length. The next
contiguous request can grow. Unread bytes expire after 10 ms, with no renewal on
hits. An explicit EOF permits a shorter cached read. A seek drops the window. On completion of a write, truncating OPENAT or size
SETATTR, the client retires the affected object’s read windows and advances the generation.
Overlapping reads can return old bytes. A stale generation cannot refill the cache. This covers aliases, partial writes and lost mutation replies.
Changes from outside the session do not participate in this invalidation.

RENAMEAT takes two directory fids, their names and a replacement flag. UNLINKAT
distinguishes files from directories. MKDIR returns the created directory attributes.
SETATTR always carries size, mode and times. Flags select the fields to apply. Each READDIR chunk contains a count followed
by name and attribute records. Attributes contain size, mode, access time, modification
time and qid. WRITE ends with a one-byte flag after the block. Zero requests STATUS.
One requests ATTRS from the same open handle after writing. WinFsp sets this flag only
on the last block of the entire write, even when the transfer spans several batches.

## Scheduling and consistency

- Follow [READDIRPLUS](https://www.rfc-editor.org/rfc/rfc1813#section-3.3.17) and send
  attributes with each name. Keep the cursor on the exporter. Bound each page and let
  stream backpressure limit outstanding bytes. Discard incomplete listings on error.
- Submit WATCH before the dependent GETATTR, READDIR, OPENAT or READ in the same batch.
  Match the acknowledgement independently and drain both replies before returning
  the batch. A rejected watch invalidates the affected cache without failing the file operation.
- Pipeline up to 64 requests of 256 KiB per batch (16 MiB). Reverse pipes cap batches
  at eight requests to bound outstanding replies. Match replies by ID, including
  out-of-order reads. File CLUNK removes the binding immediately.
  A bulk read keeps its original handle until disk work finishes. In that case
  CLUNK cannot report a later native close error. Mutations can overlap reads.
  A successful write alone makes no durability promise.
- Treat a lost mutation reply as an unknown outcome. Never retry it automatically.
  Unlike [NFSv4.1 sessions](https://www.rfc-editor.org/rfc/rfc8881#section-2.10.6),
  v9 has no persistent replay cache. Discard handles and cached state on disconnect.
- Handles reuse shared object attributes for at most 10 ms. Do not infer EOF from
  cached size alone. A directory listing is not an atomic snapshot.

READ blocks (including those in OPENAT) and WRITE set bit 31 of the string length when compressed. The lower bits count
wire bytes, including the big-endian decoded length and checksummed Snappy blocks.
Offsets refer to uncompressed bytes. The EOF marker sits outside the string.
The [codec](../mount/snappy_frame.cpp) skips blocks under 1 KiB and sends plain data
when framing would erase the savings. It defers copying raw blocks and calculating
checksums until the complete frame is known to be smaller.

The [stream scenario](../tests/mount/stream.cpp) drives a real exporter
through pipes. [TestNativeMountOpenStat](../tests/integration/mount_native_test.go) runs
the [C++ probe](../tests/mount/probe.cpp) through a real wolfSSH connection to a local Go
SSH server forwarding the exec channel to ssho-export. Run the test with verbose Go output
to see p50 and p99 for 1,000 six-byte open/read/close operations after warm-up. This covers
the SSH transport and RPC without the kernel mount driver. [Fragmentation tests](../tests/mount/sfs.cpp) reorder replies and inject
malformed frames. Independent batches share the transport.
A failed transport or invalid frame retires the stream. READDIR uses the same bounded disk pool
as bulk reads and yields the output between frames.

See [mount benchmarks](benchmark.md) and [verification](../BUILD.md#mount-verification).
