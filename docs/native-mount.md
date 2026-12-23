# Native mount verification

Use [BUILD.md](../BUILD.md) for prerequisites and [HANDOFF.md](HANDOFF.md) for migration work.
See [mount behavior](mount.md) and the [SFTP protocol](sftp.md) for expected results.

## Test without mounting

Run the [native tests](../tests/native/) first. Then run the
[connected scenarios](../tests/integration/mount_native_test.go) with the
[probe](../tests/integration/probes/mount_probe.cpp) and the real export worker.

```sh
cmake --build --preset linux-x64 --target ssho ssho-native-tests ssho-sftp-probe ssho-export
ctest --preset linux-x64 -R '^mount-' --output-on-failure
ctest --test-dir target/linux-x64 -R '^integration-mount$' --output-on-failure
```

On Windows substitute `windows-x64` in all three commands. These tests do not exercise
the FUSE or WinFsp callbacks, drive allocation or daemon cleanup.

## Filesystem checks

- Compare WinFsp attribute-only OPEN/CLOSE counts. Keep a handle open across rename,
  replacement and pool expiry and verify it still describes the original file.
- Compare cold and warm directory walks at equal RTT. Record extra requests, hit rate,
  peak memory and foreground p95 latency. Switch parents during a prefetch batch.
- Exercise direct and reverse mounts through [FUSE](../mount/mount_linux.cpp) and
  [WinFsp](../mount/mount_client_windows.cpp). Cancel startup before readiness, request
  overlapping roots and unmount while I/O is pending. Check drive and directory cleanup.
- Interrupt an SSH connection during a write. Verify that a direct reconnect rejects a
  changed host key, account, home or root. Check for duplicate writes and leaked handles.
- Exercise [export confinement](../mount/export_fs.hpp) with symlinks, reparse points,
  management directory aliases and a parent renamed during lookup. Include Windows UNC
  and WSL shares, paths beyond MAX_PATH and replacements while a handle stays open.
- Check exclusive creation, concurrent append, read-only attributes, timestamp preservation
  and allocation shrink against the backing filesystem. Compare results through an open
  handle and through the path after a rename.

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

Compare with `b20f5ef` on the same hosts, network and dataset. Include sequential reads
and writes, random 4 KiB reads, traversal and small-file opens with cold and warm caches.
Use compressible and incompressible data. Record RTT, throughput, p50/p95/p99 latency,
wire bytes, request counts, errors, CPU and peak memory.
