# SFTP import filesystem

## Path selection and startup

The account daemon directly launches [ssho-mount](native-mount.md) once per import.
The remote C++ `ssho-export --serve` resolves the home and root. The client reports identity for
conflict checks, and publishes the local path when the filesystem is ready.

Linux mounts the selected subtree at `~/n/<hostname>/<remote path>`. A broader mount
replaces an existing child after it exits. Existing parents reject child mounts.
Windows selects a drive from Z down to D and mirrors the selected subtree.

The default allows writes and deletion. Use --read-only to disable mutations.
The remote tree must be trusted. The export resolves requests from an open root handle.

## Request scheduling during bulk transfers

The [session queue](../mount/mount_scheduler.hpp) prioritizes up to 32 interactive calls
before a waiting bulk call. Each libssh session admits one owner. A bulk read or write
starts with a 2 MiB budget and can grow to 16 MiB. It drains replies before yielding. The [Linux adapter](libfuse.md) and
[Windows adapter](../mount/mount_client_windows.cpp) share the same request engine.

## Benchmarks

Use the [native probe](native-mount.md#test-without-mounting) to check the request pipeline.
Run the worker with `--stats` to collect cache hits, read and write batches, peak in-flight
requests and per-opcode counts, wire bytes, total time and longest wait in nanoseconds.

## Change notification and teardown

Read-only attributes expire after one second and directory listings after five seconds.
Writable mounts bypass these caches. Closing stdin requests shutdown. The native process
rebuilds the session after a transport failure. Remote invalidation and visit-based
prefetch remain [performance targets](HANDOFF.md).
