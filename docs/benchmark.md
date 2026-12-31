# Transport performance

[Run the benchmarks](../BUILD.md#benchmarks-and-profiling) with tracing off.
Compare rates within a workload. Raw TCP, SSH, RPC and mounted I/O cover different paths.

## Native SSH tunnel

The [tunnel test](../tests/benchmarks/tunnel.cpp) runs both SSH endpoints and Yamux on
one event loop over loopback TCP. It excludes packet capture and the daemon.
For a two-second upload run `ssho-tunnel-bench bulk/upload 2000` in the build’s bin directory.

Windows x64 Release with Tracy disabled. Tunnel rates are medians of four 900 ms runs
after SSH packet packing changes. Mount figures use five runs with exporter buffer reuse.

| Workload | Result |
| --- | ---: |
| Raw TCP loopback | 629 MB/s |
| Tunnel UDP, 65,507 bytes | 329 MB/s |
| Tunnel TCP, 65,507 bytes | 164 MB/s |
| Bulk upload / download | 118 / 114 MB/s |
| Mount solo-bulk, 80 reads | 1,497 MiB/s |
| Mount solo-stat, 6,000 calls | 44.2 µs p50 |

Bulk rates varied across runs. Repeat on the target host before drawing conclusions.

## Mount RPC under load

[Local pipes](../tests/benchmarks/mount.cpp) exclude SSH and filesystem adapters.
WSL2 Linux 6.18 x86-64 Release, medians of three runs with a 31.25 MiB/s receive budget.
Each run used 5,000 calls per operation or 100 for watches.

| Operation | Foreground p99 (ms) | Background MiB/s |
| --- | ---: | ---: |
| stat | 1.53 | 30.9 |
| readdir | 1.71 | 28.5 |
| open-small-read | 2.81 | 30.6 |
| watch-ack | 1.81 | 26.5 |
| watch-change | 4.30 | 30.4 |

## Windows mounted I/O

[WinFsp workload](../BUILD.md#mount-verification) through native SSH, loopback TCP,
the Go test server and the C++ exporter. Windows x64 Release, medians of three runs
at RPC v3 commit `56c57f8`. The cache may be warm. Reads include open and close.
Writes include close without a durability barrier. Bulk data is pseudorandom.

| Operation | p50 / p99 (ms) |
| --- | ---: |
| Stat | 0.613 / 1.362 |
| Directory | 0.623 / 1.012 |
| Directory again | 0.645 / 0.983 |
| 4 KiB | 0.577 / 1.321 |
| 4 KiB again | 0.346 / 0.636 |
| 256 KiB ifstream | 12.733 / 16.284 |
| 256 KiB ReadFile | 3.180 / 4.141 |

The 64 MiB transfer reached 56.9 MiB/s reading and 91.5 MiB/s writing.

## Interactive output

Ten paired runs measured the effect of output compression on Windows ConPTY over 10 Mbit/s SSH.

| Measure | Compression off | Compression on |
| --- | ---: | ---: |
| 71 KiB log burst | 73.7 ms | 32.2 ms |
| Key echo during output, p95 | 61.0 ms | 21.2 ms |
| Idle key echo, p95 | 16.6 ms | 16.4 ms |
| High-entropy Base64 burst | 74.6 ms | 74.4 ms |
