# SSH import filesystem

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

Small sequential reads on the default mount can grow to 256 KiB per request.
Only the next contiguous read on that handle can consume the remaining bytes.
Writes and truncations through this mount discard pending read-ahead on all handles.
Other clients and server-side writers can change bytes already in flight or prefetched.
The 10 ms read lease starts before sending OPEN or READ. Reopening or reading back at
an earlier offset goes to the server. Writes still wait for the exporter to reply.

## Reverse mounts

With `ssho mount local HOST`, the remote mount appears under `~/n/<client-hostname>` on Linux.
Run `ssho pslist` on either host and use `ssho kill ID` with the ID shown there.
The remote daemon assigns a different local ID if the originating ID is already taken.
The [remote service](../cmd/ssho/mnt_peer.go) requests unmount through a local pipe
and keeps its task lease until the worker exits. If the worker stalls for ten seconds
after a stop request, the service terminates it.

## Request scheduling during bulk transfers

The [session queue](../mount/mount_scheduler.hpp) prioritizes up to 32 interactive calls
before a waiting bulk call. One event loop owns wolfSSH. On direct writable mounts, independent READ and
attribute lookups can share up to 64 in-flight requests. Mutations drain earlier reads. A bulk read or write
starts at 2 MiB and can grow to 16 MiB over SSH. Reverse pipes cap batches at 2 MiB.
When an interactive call passes queued bulk work, the next read budget drops to 128 KiB.
Full batches double the budget again as contention clears.
The [Linux adapter](../mount/linux/client.cpp) and
[Windows adapter](../mount/windows/client.cpp) share the same request engine.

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

Each bulk READ holds one of eight slots through the last byte of its reply. Disk workers
read and compress blocks. Only one bulk writer at a time can enter the shared output queue,
so lookups and notifications can pass the rest of a batch. Mutations and close wait for
earlier reads. Small reads, metadata operations and filesystem writes still run synchronously
on the session executor and can delay other work on slow storage.

## Verification

Run the [native probe](../tests/mount/probe.cpp) and export worker without mounting.
On Linux substitute `linux-x64` for `windows-x64`.

```sh
cmake --build --preset windows-x64
ctest --test-dir target/windows-x64 -R '^(mount-|integration-mount$)' --output-on-failure
```

For [real Windows mounts](../tests/integration/mount_windows_test.go), build `ssho-mount`
and use a running WinFsp driver.

```sh
bin="$PWD/target/windows-x64/bin"
SSHO_TEST_WINDOWS_CLIENT="$bin/ssho.exe" SSHO_TEST_MOUNT="$bin/ssho-mount.exe" \
SSHO_MOUNT_PROBE="$bin/ssho-mount-probe.exe" SSHO_FS_SERVER="$bin/ssho-export.exe" go test -tags integration -count=1 \
  -run '^Test(WindowsMount.*|MountWorkerShutdown|ReverseMountDisconnect)$' ./tests/integration
```

To measure application I/O through WinFsp and the local SSH test server, run the
[Windows workload](../tests/benchmarks/mounted.cpp) separately from other tests.

```sh
cmake --build --preset windows-x64 --target ssho-mounted-bench ssho-mount ssho-export
bin="$PWD/target/windows-x64/bin"
SSHO_TEST_WINDOWS_CLIENT="$bin/ssho.exe" SSHO_FS_SERVER="$bin/ssho-export.exe" \
SSHO_MOUNTED_BENCH="$bin/ssho-mounted-bench.exe" go test -v -count=3 -tags integration \
  -run '^TestWindowsMountBenchmark$' ./tests/integration
```

Set `SSHO_TEST_UNC_ROOT` for `mount-stream-boundaries` to repeat the Windows export checks on a
share, including a WSL share. The test creates and removes its own subdirectory.
On Linux, [run integration-fuse](../BUILD.md#integration-tests) to exercise real FUSE reads,
writes, shutdown and reverse mount cleanup against a loopback SSH server. The test uses the
built workers directly and needs no installed ssho package or system sshd.

See [profiling](profiling.md) for the worker summary and Linux probes.

Run the [native mount benchmark](../tests/benchmarks/mount.cpp) with
`cmake --build --preset windows-x64 --target benchmark-mount`. It exercises the RPC
mount client and export process over pipes while a paced download runs. Compare foreground
latency percentiles under this load. The background rate includes deliberate sleeps.

See the [pre-migration Windows baseline](mount-baseline.md).

### Historical baseline

Historical Go bulk download benchmark, Windows x64 loopback,
32 readers, 30 samples per operation. Foreground p95 in milliseconds:

| Revision and client | STAT | READDIR | Open and read small file |
| --- | ---: | ---: | ---: |
| b20f5ef shared window | 202 | 554 | 541 |
| b20f5ef reserved windows | 22 | 77 | 70 |
| b9873ce Go client with native export | 165 | 649 | 486 |

The old build used the Windows mirror helper from `9bdf02a` and an added STAT case.
That Go benchmark bypassed the native mount scheduler. Watch probes changed
between versions, so their timings are not directly comparable.

## Change notification and teardown

Read-only attributes expire after one second and directory listings after five seconds.
WinFsp shares up to 64 read-only attribute handles for five seconds. Active references
keep their original file identity after eviction.

Read-only mounts [prefetch](../mount/mount_prefetch.hpp) up to ten visible subdirectories.
Four workers share the session queue and yield to foreground requests. Larger directories
only prefetch children visited in the last 30 days. Direct daemon mounts keep hashed visits
in the user's cache by account, SSH destination, user and export root. Reverse mounts use
session history.

Writable mounts bypass the attribute and directory caches. Changing grants invalidates
cached metadata and file data. Revocation retires the affected export handles. Data already
delivered to applications cannot be recalled. Shared FUSE volumes use direct I/O so reads
continue to pass through the worker.

Direct mounts reconnect after transport loss. The worker restores only the active directory
grants and checks the peer and resolved paths before serving the volume. Reverse mounts exit.
See the [shared mount integration cases](../tests/integration/native_ssh_test.go).
