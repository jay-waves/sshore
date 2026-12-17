# SFTP import filesystem

## Path selection and startup

The [launcher](../cmd/sshore/mnt.go) resolves a direct SSH destination and starts one
[ssho-mount](native-mount.md) process. The worker authenticates with libssh and opens
the SFTP subsystem. Pass an absolute remote path. The secret travels over stdin.
The launcher publishes the mount after the filesystem adapter reports readiness.

Windows tries drive letters from Z down to D and uses the worker's mirror option.
Linux creates a private temporary directory when no mount point is supplied.
The selected remote directory becomes the Linux filesystem root.

The default allows writes and deletion. Use --read-only to disable mutations.
The remote tree must be trusted. A path prefix does not confine an untrusted server.

## Request scheduling during bulk transfers

The [session queue](../mount/mount_scheduler.hpp) alternates interactive and bulk work.
Each libssh session admits one owner. A bulk read pipelines up to eight 64 KiB requests
and drains submitted replies before yielding. The [Linux adapter](libfuse.md) and
[Windows adapter](../mount/mount_client_windows.cpp) share the same request engine.

## Benchmarks

Use the [native probe](native-mount.md#test-without-mounting) to check the request pipeline.
Run the worker with --stats to collect cache hits, read batches and SFTP payload bytes.
The old Go mount benchmark does not measure this worker.

## Change notification and teardown

Read-only directory and attribute caches expire after one second. Writable mounts bypass
these caches. Windows unmounts when the launcher closes stdin. Linux uses fusermount3.

## Migration limits

The Go reverse export consumer still needs a replacement. Direct imports currently lack
automatic reconnect, remote invalidation, visit-based prefetch and hostname discovery.
The SSH-side [export handler](../internal/mnt/sftp/export.go) remains in Go.
