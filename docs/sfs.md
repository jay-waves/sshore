# shoreFS v5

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

## Header dependencies

The FUSE and WinFsp adapters use [mount_client.hpp](../mount/mount_client.hpp) and
[mount_types.hpp](../mount/mount_types.hpp). The client owns a private
[session state](../mount/mount_client.cpp). Its prefetch workers stop before the caches,
scheduler and connection are destroyed.

```text
mount_client.hpp → mount_types.hpp → types.hpp

mount_client.cpp → mount_cache.hpp, sfs_client.hpp → sfs_codec.hpp → sfs.hpp
mount_server.cpp → sfs_codec.hpp, fid_table.hpp → export_tree.hpp → export_platform.hpp → export_fs.hpp → fio.hpp
export_request.hpp → sfs.hpp, file_types.hpp
```

The client keeps its queue, transport, watches, prefetch and transfer windows in one
implementation. The [SSH client interface](../common/ssh_client.hpp) uses forward
declarations for the channel, executor context and CLI parser.

## Serving requests

The [v5 schema](../mount/sfs.hpp) declares each opcode, success replies and request
fields once. It generates the request aggregates, client reply checks and server bindings.
An RPC row binds the [filesystem method](../mount/mount_server.cpp) with the same name.
The [export tree](../mount/export_tree.hpp) selects a grant and resolves names under its root.
RENAME requires both names to share a root. Virtual directories represent ancestors of grants.

### References

HELLO attaches the session to the export namespace at fid zero. The client chooses a fresh
nonzero 64-bit fid for each WALK and OPENAT. The [fid table](../mount/fid_table.hpp) checks
uniqueness before creation or truncation and holds up to 1024 live references per session.

WALK(base, newfid, path) resolves multiple components in one operation and returns attributes.
A walked object pins a native path handle. FSTAT works even after a rename. For a walked
directory, WALK and OPENAT accept relative names beneath it. Absolute names and parent
traversal are rejected there. Virtual ancestors support LOOKUP and LIST only.

OPENAT combines traversal and data open in one round trip. Each open has its own access
rights. Multiple opens can share a read claim by native file identity. CLUNK retires one
fid after earlier reads drain. Revoking a grant retires all its fids. Disconnect releases all.

### Replies

A unary handler returns a value or OK. A streaming handler returns a request-owned producer.
The RPC writer pulls one bounded frame at a time after the previous write completes.
CHUNK keeps the ID live. END or an error STATUS completes it. LIST uses the record encoder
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

| Operation | SFTP v3 requests and extensions | RPC semantics |
| --- | --- | --- |
| HELLO | INIT, VERSION, limits, mount-v1 | Select the version, access mode and initial root |
| LOOKUP | STAT, LSTAT, REALPATH, READLINK | Query a name or link |
| WALK | — | Pin a path and return attributes |
| FSTAT | FSTAT | Query a live fid |
| LIST | OPENDIR, READDIR until EOF, CLOSE | Stream names with attributes and a final marker under one ID |
| OPENAT | OPEN, open-stat | Bind a new file fid and return attributes |
| MKDIR | MKDIR | Create a directory by name |
| READ | READ, DATA, EOF, end-markers | Positional block with optional end marker |
| WRITE | WRITE, STATUS | Positional or append, acknowledge after all bytes are written |
| SETATTR | SETSTAT, FSETSTAT, update-stat | Apply selected fields and return attributes from the same object |
| REMOVE | REMOVE, RMDIR | Require the caller's file or directory type |
| RENAME | RENAME, posix-rename | Explicit replacement policy |
| SYNC | fsync | Wait for the writable handle's barrier |
| MOUNTED | mount-v1 | Announce the mount point to the launcher |
| SPACE | statvfs | Read volume counters for a path |
| MATCH | match-sha256 | Compare a path against a 32-byte digest |
| WATCH | directory-watch | Start a tagged stream of directory invalidations |
| FLUSH | — | Stop a subscription and acknowledge completion |
| SCOPE | — | Add or revoke a managed import directory by task ID |
| CLUNK | CLOSE | Release a path or file fid |

RPC uses the existing big-endian frame, opaque nonzero 64-bit handles, attribute
fields and result codes to share the exporter directly. No SFTP client library participates
in the RPC exchange. A frame carries a 32-bit remaining length, a byte opcode and a 32-bit
request ID. HELLO uses ID 5, a selector string and a feature byte.
Use an empty selector locally, access letter plus root for standalone direct mounts, or
`peer` for reverse mounts. A managed shared import prefixes the direct selector with `S`
and its eight-character task ID. Older exporters reject this selector. Upgrade the exporter
before enabling shared imports. Only this direct SSH mode accepts SCOPE (opcode 15).

SCOPE carries two strings, the task ID and requested path. A nonempty path creates a grant
and returns its canonical directory in an extended response. An empty path revokes the
grant and returns an empty string. The final grant ends with the session. The exporter
allows up to 256 simultaneous grants. It drains preceding reads before changing grants.
READY returns the mount identity string and a 32-bit watch availability flag.
The identity starts with `r0` or `w0`. The second byte is reserved in v5.
Bit 0 requests notifications on read-only exports. The client sets bit 1 by default
to enable Snappy. Bit 2 requests timed leases. Upgrade the exporter first because
older exporters reject this bit. READY returns 2 for writable leases, 1 for
read-only watches or 0 for neither. ID zero is invalid. Peers using the
previous protocol versions fail negotiation before opening any files.

The [mount entry point](../mount/mount_main.cpp) starts one [Corosio loop](../mount/mount_loop.hpp)
per session before the RPC handshake. The loop drains pending work before releasing the pipes.
On Linux, [descriptor waits](../mount/posix/mount_io.cpp) share epoll with reads, writes and timers.
The monitor assembles scope commands across reads or waits for RPC hangup. Only the codec
reads RPC data. Lease closure cancels outstanding I/O even during the handshake.

### Admission and reply routing

The [session queue](../mount/mount_client.cpp) picks the next filesystem caller.
Only the lease holder can reserve space in the [64-request window](../mount/sfs.hpp).
On writable SSH mounts, reads and stat calls reserve one slot per request and release the
lease while waiting. Mutations, close, pipe exchanges and read-only sessions reserve the
whole window. This drains previous work and prevents later reads from overtaking a mutation.
The caller returns its slots **before** reacquiring the lease. A caller already holding that
lease may be waiting for those same slots. The runner never waits for either resource.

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
define the wire format. Strings have a 32-bit byte length. OPENAT sends base fid, new fid, flags,
mode and path. On read-only mounts the prefetch flag adds a 64-bit handle to release before
opening the new path (zero for none). The server may append a complete regular file of up
to 16 KiB after the attributes. A failed or short speculative read leaves the normal handle
usable. The client copies the payload into its bounded read cache under the existing watch
and expiry rules. Larger requests still use READ to check for growth. Only the most recent
inline handle can defer CLUNK until the next prefetch OPENAT or disconnect. Windows metadata-only
opens use WALK. Writable mounts keep explicit CLUNK. With leases, OPENAT can inline a small file
for a read handle. OPENAT after attributes and DATA after the string carry a 64-bit
session revision before any inline bytes or EOF marker. Zero denies caching.
A new revision invalidates all windows. Grants expire 10 ms from request start.

Exporters sharing a Linux network namespace or Windows logon session coordinate
by file identity through an abstract Unix socket or named event. One exporter
can grant read leases. A competing writer signals revocation and delays mutation
acknowledgement by one lease interval. Revocation lasts until the owner closes
its handles. External writers, separate hosts and read-only mounts do not join
this protocol. There is no write-back or distributed exclusive write lease.

In both modes, consecutive reads of at least 4 KiB on the same handle can double
the request size up to one 256 KiB transfer block. A writable stream that consumes a full prefetch
within the first quarter of its lease can quadruple the next request up to the same cap.
The first miss requests the caller's size. Larger requests retain their normal batching. The
[client](../mount/mount_client.cpp) returns only the requested prefix and moves
the buffer into the cache if no invalidation occurred during the transfer.
Without inline data the first writable read records only position and length. The next
contiguous request can grow. Unread bytes expire after 10 ms, with no renewal on
hits. A seek drops the window. Before each WRITE batch, truncating OPENAT or size
SETATTR, the client clears all eight windows and increments the generation under
the session lock. This covers aliases, partial writes and lost mutation replies.
Changes from outside the session do not participate in this invalidation.

MKDIR sends a path. LOOKUP sends a byte
selector and target. REMOVE and RENAME prefix their paths with one boolean byte for
directory and replacement respectively. SETATTR sends options, target and selected
attribute fields. The handle option selects an open file instead of a path.

Each LIST page contains a count followed by name and attribute records. Only END or an
error ends the request. STATUS carries only a 32-bit result code. Canonical lookup returns a path
and attributes. A link target is a single string. A snapshot carries size, mode, access time and modification time
in the exporter's existing format. READ and WRITE use handle, 64-bit offset and either
length or a byte string. SYNC and CLUNK take a single handle.

## Scheduling and consistency

- Follow [READDIRPLUS](https://www.rfc-editor.org/rfc/rfc1813#section-3.3.17) and send
  attributes with each name. Keep the cursor on the exporter. Bound each page and let
  stream backpressure limit outstanding bytes. Discard incomplete listings on error.
- Submit WATCH before the dependent LOOKUP, LIST, OPENAT or READ in the same batch.
  Match the acknowledgement independently and drain both replies before releasing the
  session. A rejected watch invalidates the affected cache without failing the file operation.
- Pipeline up to 64 requests of 256 KiB per batch (16 MiB). Reverse pipes cap batches
  at eight requests to bound outstanding replies. Match replies by ID, including
  out-of-order reads. Drain reads before mutations, barriers and close. A successful write
  alone makes no durability promise.
- Treat a lost mutation reply as an unknown outcome. Never retry it automatically.
  Unlike [NFSv4.1 sessions](https://www.rfc-editor.org/rfc/rfc8881#section-2.10.6),
  v5 has no persistent replay cache. Discard handles and cached state on disconnect.
- Keep writable metadata uncached until invalidation is wired up. Do not infer EOF from
  cached size alone. A directory listing is not an atomic snapshot.

DATA and WRITE set bit 31 of the string length when compressed. The lower bits count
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
malformed frames. The client permits one active batch per stream. A failed transport or
invalid frame retires the stream. A slow LIST currently delays subsequent operations.

See [mount benchmarks](benchmark.md) and [verification](../BUILD.md#mount-verification).
