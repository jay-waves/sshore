# SFTP import filesystem

## Path selection and startup

The account daemon directly launches [ssho-mount](../mount/mount_main.cpp) once per import.
The remote C++ `ssho-export` resolves the home and root. The client reports identity for
conflict checks, and publishes the local path when the filesystem is ready.

Linux mounts the selected subtree at `~/n/<hostname>/<remote path>`. A broader mount
replaces an existing child after it exits. Existing parents reject child mounts.
Windows selects a drive from Z down to D and mirrors the selected subtree.

The default allows writes and deletion. Use --read-only to disable mutations.
The remote tree must be trusted. The export resolves requests from an open root handle.

## Reverse mounts

With `ssho mount local HOST`, the remote mount appears under `~/n/<client-hostname>` on Linux.
Run `ssho pslist` on either host and use `ssho kill ID` with the ID shown there.
The remote daemon assigns a different local ID if the originating ID is already taken.
The [remote service](../cmd/ssho/mnt_peer.go) requests unmount through a local pipe
and keeps its task lease until the worker exits. If the worker stalls for ten seconds
after a stop request, the service terminates it.

## Request scheduling during bulk transfers

The [session queue](../mount/mount_scheduler.hpp) prioritizes up to 32 interactive calls
before a waiting bulk call. Each libssh session admits one owner. A bulk read or write
starts with a 2 MiB budget and can grow to 16 MiB. It drains replies before yielding.
The [Linux adapter](../mount/linux/client.cpp) and
[Windows adapter](../mount/windows/client.cpp) share the same request engine.

## Benchmarks

Use the [native probe](HANDOFF2-mount.md#test-without-mounting) to check the request pipeline.
Run the worker with `--stats` to collect cache hits, read and write batches, peak in-flight
requests and per-opcode counts, wire bytes, total time and longest wait in nanoseconds.

## Change notification and teardown

Read-only attributes expire after one second and directory listings after five seconds.
WinFsp shares up to 64 read-only attribute handles for five seconds. Active references
keep their original file identity after eviction.

Read-only mounts [prefetch](../mount/mount_prefetch.hpp) up to ten visible subdirectories.
Four workers share the session queue and yield to foreground requests. Larger directories
only prefetch children visited in the last 30 days. Direct daemon mounts keep hashed visits
in the user's cache by account, SSH destination, user and export root. Reverse mounts use
session history.

Writable mounts bypass these caches. Closing stdin requests shutdown. Direct mounts reconnect after
transport loss. Reverse mounts exit. See [open issues](HANDOFF.md).
