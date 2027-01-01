# Handoff — shoreFS client interfaces

[SFS v6](sfs.md) already distinguishes request tags, session fids and object qids.
The next change is on the client. [mount_client::state](../mount/mount_client.cpp)
still coordinates path routing, open files, caching, watches and transport.

## First change — follow one open file

The adapters now use fstat and fsetattr for existing fids, including size changes.
Keep stat and setattr for name-only requests so they need no temporary WALK/CLUNK.
WinFsp consumes OPENAT attributes directly. Read-only data opens can still defer
OPENAT until first read, so a rename before that read can change the lookup.

Start with OPENAT → GETATTR → READ → CLUNK. Return a move-only open file from
[openat](../mount/mount_client.cpp) to the platform adapter. Give it ownership of
the fid and per-open read state. Make stat, read, write, sync and lock operate on it.
Keep explicit close for error reporting. Destruction must never wait for network I/O.
Preserve deferred CLUNK for inline reads and release each fid exactly once.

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
