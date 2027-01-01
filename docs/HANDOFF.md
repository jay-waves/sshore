# Handoff — shoreFS client interfaces

[SFS v6](sfs.md) already distinguishes request tags, session fids and object qids.
[mount_client::file](../mount/mount_client.hpp) owns a single fid. WALK and OPENAT
populate a move-only file. FUSE and WinFsp use it for attributes, I/O and close.
Name-only requests still use stat and setattr without a temporary WALK/CLUNK.

## Follow one open file

Explicit close reports RPC errors. Destruction queues unclosed fids for batched
release before the next WALK or OPENAT. Disconnect releases the rest. Inline
reads retain the OPENAT piggyback. The session must outlive its files.

WinFsp consumes OPENAT attributes directly. Read-only data opens can still defer
OPENAT until first read, so a rename before that read can change the lookup.
Sequential progress still lives in the shared read windows keyed by fid.
Preserve lease expiry and invalidation when changing ownership of that state.

Use the following ownership boundaries as the migration guide. Introduce each type
when moving its state and callers together.

| Owner | Responsibility |
| --- | --- |
| Session | RPC routing, tags, fid allocation, admission, cancellation and disconnect |
| Attachment | Root fid, prefix selection, relative lookup and revocation |
| Directory entry | Parent and name, including negative lookups and rename invalidation |
| Inode | Shared attributes and invalidation for aliases within an attachment |
| Open file | Independent fid, rights, locks and sequential read position |

Treat qid.version as a change hint. Scope qid.path to the live attachment. Keep
[cache budgets](../mount/mount_cache.hpp) shared across opens. Retain names only
where lookup or invalidation needs them. Avoid a second full directory tree.

## Concurrency review at fd2ed32d

Static review only. No new timings. First fix idle CLUNK and measure the two ends
of OPENAT separately. Keep the v6 consistency contract while changing scheduling.
Allowing stale reads cannot make it safe to destroy a fid under an active reader.

### Where work actually waits

- [Adapter](../mount/windows/winfsp_bridge.cpp) WinFsp shares file.io for reads, takes it
  exclusively for other handle I/O and excludes name users during rename/remove. These guards
  span dispatch.
- [Client](../mount/mount_client.cpp) drive submits one exchange per batch. Only writable SSH
  READ and the attributes helper pass a releasable guard through exchange. OPENAT, WRITE, CLUNK,
  read-only mounts and pipes reserve all 64 credits.
- [Runner](../mount/mount_loop.hpp) One context thread runs RPC coroutines. The calling thread
  waits on done. The 30 s RPC timeout starts after client admission.
- [Wire](../mount/sfs_client.hpp) Each tag routes to a flight and index. The writer mutex covers
  a batch. A single reader dispatches interleaved replies. The flight joins its last reply
  before drive returns credits.
- [Exporter](../mount/mount_server.cpp) READ over 4096 bytes goes to a disk pool. Smaller reads
  and ordinary metadata dispatch run inline. Bulk slots remain charged through the last reply
  byte.

The exporter has **eight** bulk slots (2 MiB / 256 KiB). The client can submit
64 full blocks (16 MiB) in one exchange. The ninth large READ can stall packet
intake. In the ordinary dispatch path every op except READ and GETATTR drains
earlier bulk work, including read-only OPENAT, WALK and CLUNK. A slow reader of A
can delay opening unrelated B twice. READDIR also sends its chunks in a loop.
WATCH, FLUSH and setup have separate paths. The server's FLUSH targets subscriptions,
so it cannot currently retire an arbitrary cancelled READ.

This is a latency hypothesis. Larger client windows can hide RTT. The existing
[pipe results](benchmark.md#shorefs-under-load) show 2.81 ms p99 for open-small-read
at 30.6 MiB/s background traffic. They exclude SSH and kernel adapters. The Windows
table is from v3. Neither establishes a regression at this revision.

### Two correctness checks before increasing concurrency

1. **Idle CLUNK.** [WinFsp metadata expiry](../mount/windows/client.cpp) drops the
   last shared reference. The file destructor only enqueues its fid. Only a later
   WALK or OPEN drains it. The [Windows test](../tests/integration/mount_windows_test.go)
   expects two closes within seven seconds after the last close without another open.
   Static prediction: an idle connection can miss both. The same fallback can retain
   locks. Schedule one coalesced drain on retirement, bound it to session lifetime and
   never wait for admission on the runner. Keep explicit close and the single inline
   piggyback. Avoid allocating from a noexcept destructor. Do not report deferred
   CLUNK errors as synchronous close results.
2. **Identity before first read.** In read-only WinFsp data opens, stat(A) can succeed,
   A can be replaced, then lazy OPENAT(A) can return the replacement. Cache expiry
   cannot fix that. Test replacement before the first read separately from replacement
   after it. Bind data opens at Open when identity is promised. Keep metadata-only WALK
   pooling. Measure extra RPCs and preserve directory, symlink and access checks.

### What the lease buys

The session queue lease is local admission. The [10 ms read grant](../mount/mount_protocol.hpp)
is permission to reuse bytes. Neither is an exclusive writer lock.

- Writable sessions negotiate grants. [Client reads](../mount/mount_client.cpp) start
  the deadline before dispatch. A reply arriving after 10 ms can satisfy the caller
  but cannot populate a valid grant. At RTT above that threshold measure useful hits
  and discarded speculative bytes before tuning read-ahead. A grant does not bound
  how late a read already in flight can complete.
- [Eight shared windows](../mount/mount_cache.hpp) track consumed bytes per fid.
  WRITE, truncating OPENAT and size SETATTR invalidate all before dispatch. A generation
  check prevents stale repopulation. The [exporter](../mount/sfs_session.hpp) advances
  a session revision before mutation, even on some failures. A newer grant clears all
  windows. This covers aliases conservatively. Keep it until alias-aware invalidation
  is proven. Never treat the last reply's revision as proof for a mixed-version batch.
- Read-only sessions can negotiate WATCH instead. The client TTLs are one second for
  data and attributes and five seconds for listings. WATCH may shorten them. They
  are not end-to-end bounds. [FUSE](../mount/linux/client.cpp) selects direct I/O for
  writable or scoped mounts. Ordinary read-only mounts can also hit the
  [kernel page cache](https://www.kernel.org/doc/html/latest/filesystems/fuse/fuse-io.html).
- [Claim lookup](../mount/fid_table.hpp) shares an owned marker by native file key.
  [Linux](../mount/linux/fio.cpp) uses an abstract socket in one network namespace.
  [Windows](../mount/windows/fio.cpp) uses a local named event. A competing writable
  open signals the owner. Direct local writers, other hosts and read-only exports
  do not all participate. A marker can also be unavailable without contention.

**Potential write bottleneck.** For an unowned claim, mutate sets wait_for_lease.
The exporter modifies the file first and then delays its reply **and packet intake**
by 10 ms. This repeats per WRITE, even if the client did not negotiate grants.
For 64 successful full blocks on that path, 640 ms of timers alone implies at most
25 MiB/s before I/O costs. This is arithmetic, not a benchmark. The delay protects
other readers after acknowledgement. It does not hide intermediate data.

Test A grants, B opens for writing, A closes, C acquires a fresh marker while B
remains open. B's existing claim does not automatically signal C on every write.
Do not reduce this to a one-time delay without proving that new grants are excluded.
First count waits by cause. Then consider overlapping independent work during the
delay while preserving dependent reply order, fsync and failure semantics.

### Scheduling changes in order

1. Instrument queue wait, writer wait, server drain, disk, reply write and caller
   wake separately using [USDT](profiling.md). Correlate by session and tag. Include
   in-flight bytes, oldest request, lease delays, useful prefetch bytes and p99.
   Compare one change at a time against the same checkout's baseline.
2. Pin the [open file](../mount/fid_table.hpp) on the server executor before disk
   submission. Today the worker calls file_for on the shared table. The global drain
   protects table access, handle lifetime and revision reads. Removing it alone races
   bind, close and revoke. Pass owned request data and a stable reference to workers.
   Keep table mutation on the executor. Reject new uses after close or revocation,
   drain prior users before releasing the native handle and preserve the 1024 fid cap.
3. Allow independent existing-file read opens to overlap. Separate creation, truncate
   and piggyback close. Reserve the new fid and consume pending_close exactly once.
   Preserve WATCH renewal ordering and validate attachment lifetime before publishing
   a result. A stale cache generation can suppress caching but cannot authorize a
   revoked fid. Move blocking open/stat work off the runner only with owned paths.
4. Move credits to the executor at the `TODO(tag admission)` sites. Await credits
   before taking the writer. Keep bounded tags and bytes, and let control operations
   progress under saturation. Return one credit per terminal response. WATCH retains
   its tag after acknowledgement. Keep request buffers alive until send and receive
   finish. On cancellation drain replies or fail the session before reusing tags.
   Retain the existing eight-frame pipe limit until duplex progress is proven.
5. Refill large READs by completed tag while preserving contiguous delivery. Keep
   batching, compression, inline reads and the EOF check. A late block after an early
   short read cannot fill a hole. Bound speculative bytes and drain unused responses.
   Test same-fid disjoint reads. Order conflicting writes across aliases and fence
   truncate and fsync. Keep namespace mutations conservative initially. Remove the
   ticket policy only if foreground p99 stays healthy under bulk load.

### Consistency policy for personal and shared use

Default to cached reads with the existing invalidation rules. After a successful
write, a later same-session read must not reuse older cached bytes. Concurrent reads
may observe different points in time. A multi-block read has no snapshot guarantee.
Separate opens of the same inode and hard links can conflict even on a single PC.
Keep atomic namespace replacement where supported, append semantics per native
operation, explicit sync and error propagation. Never retry an ambiguous append.

[DuckDB's optimistic concurrency][duckdb]
has transaction boundaries, versions and rollback. Here WRITE touches the live file.
The [write probe](../tests/mount/probe.cpp) deliberately exercises a failed middle
block with later successful blocks. Restoring old bytes can overwrite another
writer. [qid.version](../mount/fio.hpp) folds a timestamp into 32 bits and the
session revision is local. Neither is a cross-session compare-and-swap token.
For cooperative whole-file publishing, stage a sibling, sync it, then replace under
a common writer gate. Validate the expected generation inside that gate. Define
directory durability separately. This cannot make a directory tree transactional.

**Optional exclusive writer mode** is reasonable for a bounded job if measured demand
justifies a coordinator. Treat it as a future protocol feature. No new CLI or v6
promise. Distinguish three user needs.

| Need | Smallest useful contract |
| --- | --- |
| Fresh reads | Bypass data and metadata caches and revalidate kernel cache behavior. No snapshot. |
| One cooperating writer | Gate all exporters. Readers can see intermediate writes. |
| All-or-nothing publication | Stage immutable output and switch one reference. |

Start with a whole export, not arbitrary path prefixes. A coordinator shared by
all participating exporters must stop new conflicting admissions, drain admitted
mutations, cover pre-existing writable fids, then grant ownership. Check every
mutation including create, truncate, setattr, rename, unlink and writes via aliases.
Reject overlapping exports or coordinate them together. On disconnect fence the old
owner and drain its jobs before reassignment. A timeout alone cannot stop a late
worker. Keep readers out too if the job needs invisible intermediate state.

Do not implement this with the existing LOCK RPC alone. It is an open-file byte
range lock. Neither platform adapter forwards a job-wide lock. Linux
[OFD locks](https://man7.org/linux/man-pages/man2/fcntl_locking.2.html) are advisory.
Windows [LockFileEx](https://learn.microsoft.com/en-us/windows/win32/api/fileapi/nf-fileapi-lockfileex)
does not cover mapped views. A replaced pathname can refer to a different file.
Direct writers outside the coordinator remain outside the guarantee. Do not promise
safe shared database access on this basis.

### Validation matrix for the next implementation

- Extend [concurrent reads and lease break](../tests/integration/mount_native_test.go).
  Hold A's first reply and require B to arrive before releasing A. Repeat with two
  OPENATs, a bulk READ plus unrelated OPENAT, and 4096 vs 4097 byte reads. Use a
  bounded timeout. Separate client admission from exporter scheduling with a disk
  completion gate. The existing pairReads proxy holds the first request before forwarding.
  It only proves client overlap.
- Exercise writable SSH, read-only SSH and pipes separately. Compare client depths
  1, 8 and 64 at low RTT and above 10 ms. Include unrelated writers, hard links,
  grant owner turnover and nonparticipating local writes. Measure stale hits after
  acknowledgement, throughput, tail latency and memory. Reject throughput gains
  that starve WATCH, FLUSH, CLUNK or foreground stat.
- Extend [wire tests](../tests/mount/sfs.cpp) for cancellation during send/receive,
  out-of-order EOF, duplicate terminal tags and WATCH handoff. Race close and revoke
  against disk completion. Verify no extra CLUNK, stale publication or leaked credit.

[duckdb]: https://duckdb.org/2024/10/30/analytics-optimized-concurrent-transactions

## Acceptance

- Rename and replace a name while the original open still reads the original object.
  Closing one open leaves sibling opens usable. Revocation invalidates derived fids.
- Preserve one-round-trip OPENAT, inline reads, batching, compression and leases.
  Keep WATCH and FLUSH on the existing Corosio loop.
- Update [FUSE](../mount/linux/client.cpp) and [WinFsp](../mount/windows/client.cpp)
  together. Remove superseded entry points. Keep the v6 wire format unchanged.

Batch edits before one [validation pass](../BUILD.md#mount-verification).
At d3737d9c the final virtual-root EACCES fix and its regression case were unverified.
Include [TestNativeMountOpenStat](../tests/integration/mount_native_test.go) and the
[RPC probe](../tests/mount/rpc_probe.cpp) in that pass.
