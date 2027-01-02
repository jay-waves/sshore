# SSH import filesystem

## Ownership

See also [tunnel ownership](tunnel.md#ownership). An owner controls destruction. A borrower must finish first. The two worker processes
exchange messages only. Neither can retain an object in the other process.

| Owner | Owns | Borrows |
| --- | --- | --- |
| Mount worker | [loop](../mount/mount_loop.hpp), client and adapter lifetime | SSH channel and context supplied by the launcher |
| FUSE or WinFsp open | [file](../mount/mount_client.hpp) and/or immutable directory snapshot | client until close |
| [Client file](../mount/mount_file.cpp) | fid, attachment, qid and WATCH hint | session |
| [Client session](../mount/mount_session.hpp) | attachments, cache, subscriptions, RPC client, background workers | loop and transport |
| [Subscriptions](../mount/mount_session.cpp) | directory LRU and dirty flags | attachment routing and cache |
| [RPC client](../mount/mount_loop.cpp) | tag router, pipe adapter, WATCH listener | batch and callback until completion |
| [Export entry](../mount/export_main.cpp) | export session | context and optional SSH channel |
| [serve_export](../mount/mount_server.cpp) | export link and RPC server | export session |
| RPC server | disk executor, bounded read slots and subscriptions | export link and session |
| [Export session](../mount/sfs_session.hpp) | export tree and fid table | none from the mount client |
| [Fid table](../mount/fid_table.hpp) | walked nodes, opened handles and claims | stable attachment roots in the tree |

Core calls go from platform adapters to [file](../mount/mount_file.cpp),
[directory](../mount/mount_directory.cpp), [attributes](../mount/mount_attributes.cpp)
and [namespace](../mount/mount_namespace.cpp) operations, then through the session to
[RPC](../mount/sfs_client.hpp) and I/O. The codec works on wire types and byte buffers. The cache owns
values and numeric keys. It never owns an open file or the loop. Each client file owns one fid by value.
Explicit close sends CLUNK and reports the result. Destruction on a filesystem caller
thread closes an unclaimed fid through the same RPC and discards any error.
The session and its runner must outlive every file.

Workers and retained callbacks borrow session state. Stop workers, cancel and join
the listener, then destroy subscription and cache state. Keep the loop alive until then.
On the exporter, CLUNK drops the binding. Root revocation waits for outstanding replies.

### Buffer lifetime

- A tag borrows its flight through the terminal frame. WATCH then retains a callback
  with a separate lifetime. A request arena cannot own its dirty flag.
- Construct tasks inside the Capy launcher so frames use the executor's allocator.
  Tag routing nodes and temporary request vectors use Capy's recycling memory resource.
  The current pool covers allocations up to 2 KiB. [Writes](../mount/mount_file.cpp)
  reuse larger compression scratch across windows of one call.
- The fid table and each bulk READ coroutine share the opened file through a `file_pin`.
  The coroutine releases its pin when disk work finishes. Only the reply buffer stays
  reserved through output. Rebinding the number cannot retarget a read.
- A fid owns one open instance. Its WATCH path is a subscription hint. Closing it retires
  its read window and sends CLUNK. No name or object entry owns a fid.
- The [object cache](../mount/mount_cache.hpp) owns attributes by attachment and qid.path.
  Handles reuse those attributes for 10 ms. WinFsp requests fresh size for constrained
  writes and positional handles writing at EOF.
- A write or size change invalidates read windows once on completion, including partial
  failure. Overlapping reads may return old bytes. Only the current epoch can publish,
  and all fragments of a leased read must carry the same nonzero revision.

## Path selection and startup

The first SSH import starts one [mount worker](../mount/mount_main.cpp) and one remote
exporter. Linux mounts the virtual filesystem at `~/n/<hostname>`. Windows selects a drive
from Z down to D. The CLI returns the path of the requested directory inside that volume.

```text
ssho mount dev:/home/jay        ssho mount dev:/data
                    │                    │
                    └───────┬────────────┘
                            ▼
                     ~/n/dev/ or Z:\
                     ├── home/
                     │   └── jay/
                     └── data/
```

Here `home` is a synthetic directory. It lists only `jay`. Accessing an unrelated sibling or
creating a file in the synthetic parent fails. Granting `dev:/home` exposes that subtree.
Revoking the parent restores the filtered listing and leaves the child grant in place.
An explicit `/`, including the default for `ssho mount dev`, grants the whole remote root.

[Import reuse](../cmd/ssho/mount_scopes.go) requires the same host operand, resolved SSH
destination and identity settings, SSH arguments, access mode and reconnect policy.
Incompatible sessions cannot claim the same remote hostname. Each successful request gets
a task ID, including duplicate grants. Use `ssho kill ID` to revoke one grant. The final
release closes the worker's stdin and waits for unmount. A failed worker affects every
grant on that volume. A failed directory lookup leaves existing grants in place.

The [exporter](../mount/mount_server.cpp) opens the authorized directories and resolves
file operations relative to the most specific matching handle. It synthesizes ancestors
without opening their real directories. A rename must stay within one selected root
and drive. When a Windows host exports `/`, its logical drives appear as `c`, `d` and so on.
The default allows writes and deletion. Use `--read-only` to disable mutations.
The remote tree must be trusted.

Small sequential reads on either mount can grow to 256 KiB per request.
Only the next contiguous read on that handle can consume the remaining bytes.
Writes and truncations discard read-ahead across handles of the same object.
Other clients and server-side writers can change bytes already in flight or prefetched.
Both access modes use weak consistency. A read grant expires 10 ms from request start.
Another exporter can acknowledge a write while granted bytes are still readable.
This interval bounds reuse of those bytes only. Reads spanning blocks have no snapshot.
Writes wait for a reply. Use explicit sync for durability.

## Reverse mounts

With `ssho mount local HOST`, the remote mount appears under `~/n/<client-hostname>` on Linux.
Run `ssho pslist` on either host and use `ssho kill ID` with the ID shown there.
The remote daemon assigns a different local ID if the originating ID is already taken.
The [remote service](../cmd/ssho/mnt.go) requests unmount through a local pipe
and keeps its task lease until the worker exits. If the worker stalls for ten seconds
after a stop request, the service terminates it.

## Request scheduling during bulk transfers

The [RPC loop](../mount/mount_loop.cpp) schedules exchanges on the connection.
SSH and reverse pipes share the same tag router. Attach and detach serialize
namespace changes.
The [tag router](../mount/sfs_client.hpp) admits up to 64 requests and replenishes capacity
on terminal replies. Bulk transfers adapt between 2 and 16 MiB over SSH and use at most
2 MiB on reverse pipes.
The [Linux adapter](../mount/linux/client.cpp) and
[Windows adapter](../mount/windows/client.cpp) share the same request engine.
The [WinFsp bridge](../mount/windows/winfsp_bridge.cpp) admits concurrent positional
writes. Flush, resize, append and constrained writes exclude writes on the same
registered node. Close waits for handle users and releases namespace locks before CLUNK.

## Export file I/O

[fio::dir and fio::file](../mount/fio.hpp) own the platform handles. The exporter opens
children relative to a pinned directory with [openat2](../mount/linux/export_fs.cpp)
or [NtCreateFile](../mount/windows/export_fs.cpp). Positional reads fill the reply buffer
directly. Writes borrow the received bytes until completion. Append uses the kernel's
end-of-file operation on each write. A directory name remains valid until the next cursor
step, so the exporter encodes each entry immediately.

The [export session](../mount/mount_server.cpp) runs RPC input, reply writes, directory
notifications and the managed stop monitor on one Corosio event loop. Linux registers
the stdio descriptors and inotify with epoll. The first change starts a 2 ms coalescing
interval. On Windows, thread pool I/O callbacks wake the Capy coroutine when a directory
read completes. Neither platform needs a timer for idle subscriptions.

The [exporter](../mount/mount_server.cpp) awaits filesystem requests on a shared disk pool.
It processes session changes in wire order, so a slow write can delay the next request
while the reactor continues sending replies and watch notifications. ATTACH and native
watch registration still run on the reactor.

READs of every size, OPENAT first reads and READDIR streams share eight slots, held through
the last byte of each reply. Workers read and compress pinned files or enumerate an owned
directory cursor one frame at a time. Virtual entries are copied before enumeration.
Only one bulk writer enters the output queue at a time, so metadata and notifications can
pass queued blocks. Writes can overlap pending reads. File CLUNK removes the binding while
a pending read retains its pin. Revoking an attachment drains outstanding bulk work.

See [mount verification](../BUILD.md#mount-verification) for real filesystem tests and
[benchmarks](benchmark.md) for RPC and WinFsp measurements.

## Change notification and teardown

Both access modes negotiate WATCH and read leases. ATTACH supplies the root qid.
Each cached directory maps a child name to a qid or a negative result. WALK populates
each traversed edge and the final attributes. Relative operations start at the directory
fid’s identity. Full paths are only routing inputs, never cache keys.

Bindings, path attributes and directory snapshots expire after 100 ms. READDIR builds
a child index outside the session lock. Lookups materialize visited children in the same
object cache as WALK, OPENAT and GETATTR. A rename retires the source and destination
bindings and reuses a known moved identity. Descendants stay with their parent object.
Unlink removes the binding. An open fid continues to address its original object.

WinFsp metadata opens own independent walked fids. FUSE walks each real directory
before listing its fid. Only virtual grant ancestors need path-based enumeration.

Mounts [prefetch](../mount/mount_directory.cpp) up to ten visible subdirectories.
Up to four tasks on the session's Capy thread pool drain the latest batch. They yield to
foreground requests at the session queue and wait for RPCs off the reactor. Larger directories
only prefetch children visited in the last 30 days. Direct daemon mounts keep hashed visits
in the user's cache by account, SSH destination, user and export root. Reverse mounts use
session history.

Local mutations advance the session generation. Older replies cannot repopulate the cache.
WATCH delivery can shorten a lease. Installing a watch never extends it. FUSE caches positive
names for 10 ms and always consults the worker for attributes and data. Changing grants invalidates
cached metadata and file data. Revocation retires the affected export handles. Data already
delivered to applications cannot be recalled. Shared FUSE volumes use direct I/O so reads
continue to pass through the worker.

Direct mounts reconnect after transport loss. The worker restores only the active directory
grants and checks the peer and resolved paths before serving the volume. Reverse mounts exit.
See the [shared mount integration cases](../tests/integration/native_ssh_test.go).
