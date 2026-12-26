# Native mount verification

Use [BUILD.md](../BUILD.md) for prerequisites and [HANDOFF.md](HANDOFF.md) for open issues.
See [mount behavior](mount.md) and the [SFTP protocol](sftp.md) for expected results.

## Test without mounting

Run the [native tests](../tests/mount/) first. Then run the
[connected scenarios](../tests/integration/mount_native_test.go) with the
[probe](../tests/mount/probe.cpp) and the real export worker.

```sh
cmake --build --preset linux-x64 --target ssho ssho-native-tests ssho-sftp-probe ssho-export
ctest --preset linux-x64 -R '^mount-' --output-on-failure
ctest --test-dir target/linux-x64 -R '^integration-mount$' --output-on-failure
```

On Windows substitute `windows-x64` in all three commands. These tests do not exercise
the FUSE or WinFsp callbacks, drive allocation or daemon cleanup.

## Filesystem checks

The [Windows suite](../tests/integration/mount_windows_test.go) covers drive allocation,
subtree selection, writable renames, concurrent reads and junction removal. It holds an
attribute-only handle past pool expiry, reuses the original name and checks the updated
size of the renamed file. [Shutdown tests](../tests/integration/mount_native_test.go)
exercise transport loss and owner EOF. Run both with a working WinFsp driver.

```sh
bin="$PWD/target/windows-x64/bin"
SSHO_TEST_WINDOWS_CLIENT="$bin/ssho.exe" SSHO_TEST_MOUNT="$bin/ssho-mount.exe" \
SSHO_FS_SERVER="$bin/ssho-export.exe" go test -tags integration -count=1 \
  -run '^Test(WindowsMount.*|MountWorkerShutdown)$' ./tests/integration
```

- The attribute test counts OPEN and `open-stat` together. Two opens within the lease
  use one remote handle. A third after expiry creates a second handle. Both CLOSE requests
  arrive after the last references are released.
- Compare cold and warm directory walks at equal RTT. Record extra requests, hit rate,
  peak memory and foreground p95 latency. Switch parents during a prefetch batch.
- Exercise direct and reverse mounts through [FUSE](../mount/linux/client.cpp) and
  [WinFsp](../mount/windows/client.cpp). Cancel startup before readiness, request
  overlapping roots and unmount while I/O is pending. Check drive and directory cleanup.
- Interrupt an SSH connection during a write. Verify that a direct reconnect rejects a
  changed host key, account, home or root. Check for duplicate writes and leaked handles.
- Exercise [export confinement](../mount/export_fs.hpp) with symlinks, reparse points,
  management directory aliases and a parent renamed during lookup. Include Windows UNC
  and WSL shares, paths beyond MAX_PATH and replacements while a handle stays open.
- The [probe](../tests/mount/probe.cpp) checks exclusive creation, moved-handle reads,
  timestamps and path reuse. Check concurrent append, read-only attributes and allocation
  shrink through the mounted filesystem and compare against the backing store.

## Concurrency and throughput

- Trace [parallel reads](../mount/export_reads.hpp) to distinguish overlapping disk reads
  from outstanding requests. Delay the first reply, then close the handle or disconnect.
  Verify reply ordering at the caller and that no read outlives its handle.
- Force [watch](../mount/mount_watch.cpp) overflow and rename across directories during
  a cache fill. Check both parent listings, cached misses and results arriving after reset.
  Exercise directory entry and byte limits across multiple pages.
- Under a bulk download, measure foreground STAT, small reads and directory changes with
  the [responsiveness benchmark](../tests/benchmarks/mount_test.go). Set
  `SSHO_SFTP_PROBE` and `SSHO_FS_SERVER` to the probe and export executables.

```sh
go test ./tests/benchmarks -run '^$' -bench BenchmarkMountResponsiveness
```

Windows x64 loopback sample with `-benchtime=100x` and 32 bulk readers, in milliseconds.
The Go client uses paced replies. Watch samples use the native probe and report p95 only.

| Operation | p50 | p95 | p99 |
| --- | ---: | ---: | ---: |
| STAT | 159.9 | 164.1 | 165.6 |
| READDIR | 642.1 | 651.1 | 654.7 |
| Open and read small file | 476.0 | 488.3 | 497.3 |
| Watch acknowledgement | — | 0.176 | — |
| Watch change | — | 65.2 | — |

Compare with `b20f5ef` on the same hosts, network and dataset. Include sequential reads
and writes, random 4 KiB reads, traversal and small-file opens with cold and warm caches.
Use compressible and incompressible data. Record RTT, throughput, p50/p95/p99 latency,
wire bytes, request counts, errors, CPU and peak memory.
