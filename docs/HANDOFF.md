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

## Next — tag admission

[sfs::client](../mount/sfs_client.hpp) routes replies by tag. A flight still joins
the whole batch. The session still reserves credits and serializes OPENAT.
Follow the `TODO(tag admission)` sites in [mount_client](../mount/mount_client.cpp).
Move admission to the executor before removing the session barrier. Return a credit
on each terminal reply, preserve WATCH ownership and keep the writer free while
waiting for capacity. Then overlap independent read-only opens and refill READs
without waiting for the slowest response in each batch.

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
