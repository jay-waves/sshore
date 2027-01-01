# shoreFS handoff

## Object and name lifetimes

[File](../mount/mount_client.hpp) owns a session reference by pointer and a move-only fid.
Keep the client alive until its files close. Use the fid for data, metadata, sync,
locks and directory operations. Use a parent fid and relative name for namespace work.
A root-relative operand remains available to path-based adapters. Virtual ancestors
and the Windows drive list have no native file to walk.

Compare live objects by session, attachment and qid.path. Ignore qid.version for identity.
[Cache](../mount/mount_cache.hpp) shares read-only attributes by attachment and qid.
Read windows follow individual fids. A directory snapshot for an open handle must
match its identity even if another directory now has the same name. WATCH hints and
prefetch still use names. WinFsp binds a data handle at open, before the first read.
Explicit close reports errors. Deferred CLUNK can run at idle or ride a later OPENAT.

## Where concurrency lives

See [protocol responsibilities](sfs.md#implementation-boundaries). Keep transport and
deadlines in the loop, tag routing in the stream and cache publication in the client.
A request has a tag. Coroutines can submit batches and share one reader. Reserving a
full batch before dispatch used to couple unrelated calls to its slowest reply.
Now each terminal reply returns capacity. A read grant controls cache reuse only.
Keep in-flight work bounded to limit queued bytes and preserve foreground progress.

The exporter resolves fids on its executor. Disk work borrows a stable file reference.
Drain before destruction, revocation or mutation, including OPENAT carrying a release.
Eight bulk slots cover disk work through reply delivery. Reads up to 4096 bytes,
metadata and opens still run on the executor. A slow filesystem can stall dispatch.
Measure this separately from client overlap before adding worker handoffs.

Writable mounts invalidate local read windows on mutation. A competing exporter
signals revocation without sleeping for 10 ms per write. Outstanding grants can
still serve stale bytes. The timer starts before dispatch and cannot bound external
writes, kernel caching, read-only caches or the age of in-flight replies.

## Consistency policy for personal and shared use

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

## Windows runtime audit of d04806df

MSVC Release, local pipes, real exporter. Temporary probes recorded operation, tag,
base fid and operand length at submission, dispatch, fid resolution and native enumeration.
Reproduce with the Windows preset binaries under target/windows-x64/bin.

```text
ssho-native-tests.exe --test-case=shoreFS*
ssho-native-tests.exe --test-case=mount-cache*
ssho-mount-probe.exe --local ssho-export.exe directory
ssho-mount-probe.exe --local ssho-export.exe transfer
```

- Initially 6 of 11 wire cases failed. VERSION tag 1 returned NEGOTIATED (243).
  Immediately after insertion the pending table iterated key 1 but could not find 1.
  Changing only the route index to the project hash_map restored both handshake and
  all wire cases. The underlying compiler or container cause remains unisolated.
- In directory, tag 13 sent READDIR on fid 2 after rename. Resolution received zero
  bytes, relative_path produced a dot, then Windows open_child passed zero bytes
  relative to the pinned handle. Tags 14 and 17 repeated this on fids 5 and 2.
  The follow-up keeps the empty name for a walked fid. Linux supplies a dot only
  when opening the independent directory cursor. SETATTR uses the open file or
  reopens the walked handle directly. Only named mutations resolve an entry.
- In transfer, 640 creates used base 1 and 114-byte operands. A temporary variant
  walked listing once, used base 5 and 105-byte leaves and listed via that fid.
  Whole-probe client frame counts were 1326 and 1327 respectively. Reuse a parent
  already owned by the caller. Adding a WALK per open would cost another round trip.
- The pipe path serializes exchanges. It cannot verify SSH capacity or fairness.
  Code inspection found single-request sends ignored depth and used all 64 slots.
  They now honor depth on multiplexed transports. WATCH-prefixed batches still
  take exclusive admission. Test saturation with 64 independent calls.
- WinFsp now takes attributes from WALK for directory and metadata opens. A metadata
  pool hit stats its existing fid. Existing data opens still check type by name because
  FILE_READ_DATA also requests directory listing access. Virtual ancestors need a
  namespace lookup. Measure these paths on a mounted volume.

Before the static follow-up, 11 wire cases, 9 cache cases and local handles, transfer,
paths, directory, watch, watch-reset, rpc-read-only, remove and boundaries passed.

## Validation still needed

- Run [wire tests](../tests/mount/sfs.cpp), [RPC probes](../tests/mount/rpc_probe.cpp)
  and the [Windows identity case](../tests/integration/mount_windows_test.go).
  The [proxy](../tests/integration/mount_native_test.go) proves client overlap only.
  Gate disk completion separately to check OPENAT during a bulk read and compare
  4096 with 4097 byte reads. Follow [mount verification](../BUILD.md#mount-verification).
- Exercise writable SSH, read-only SSH and pipes separately. Compare client depths
  1, 8 and 64 at low RTT and above 10 ms. Include unrelated writers, hard links,
  grant owner turnover and nonparticipating local writes. Measure stale hits after
  acknowledgement, throughput, tail latency and memory. Reject throughput gains
  that starve WATCH, FLUSH, CLUNK or foreground stat.
- Extend [wire tests](../tests/mount/sfs.cpp) for cancellation during send/receive,
  out-of-order EOF, duplicate terminal tags and WATCH handoff. Race close and revoke
  against disk completion. Verify no extra CLUNK, stale publication or leaked credit.

[duckdb]: https://duckdb.org/2024/10/30/analytics-optimized-concurrent-transactions
