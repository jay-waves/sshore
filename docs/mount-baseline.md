# Windows mount performance

## Gigabit LAN target

Use 100 MiB/s in each direction as a local screening target for sustained sequential
I/O on incompressible data. This project target allows about 16% overhead against
1 Gbit/s (119.2 MiB/s). A [Linux NAS comparison](https://blog.jklr.org/2019/08/27/nas-performance-sshfs-nfs-smb.html)
found SSHFS and NFS close to link speed with fio, 2 GiB, 128 KiB blocks and depth 4.
Results depend on the path. A [separate SSHFS test](https://obviy.us/blog/comparing-sshfs-rclone-mount/)
reported only 18.1 MB/s read and 91.9 MB/s write with dd on 1 Gbit/s connections.
These workloads provide context only. Confirm LAN performance on two hosts.

Windows x64 Release at a64f5c1 with the Snappy default change, three runs of the
[mounted workload](mount.md#verification) described below. Production already requested
Snappy. Each value is the median of the three per-run statistics.

| Operation | p50 ms | p99 ms |
| --- | ---: | ---: |
| Stat | 0.652 | 1.258 |
| Directory | 0.630 | 1.926 |
| 4 KiB | 0.563 | 1.150 |
| 4 KiB again | 0.337 | 0.711 |
| 256 KiB ifstream | 14.366 | 18.113 |
| 256 KiB ReadFile | 3.430 | 4.889 |

64 MiB reads reached 64.7 MiB/s (range 64.4–65.0), writes 90.3 MiB/s (83.4–94.9).
Both fall short on loopback. The 4.2× difference between the two 256 KiB medians
suggests measuring request sizes. The [client](../mount/mount_transfer.cpp) splits
each callback into blocks of up to 256 KiB and waits for the batch. A callback of
256 KiB or less can issue only one data request regardless of the 64-request limit.
Measure callback sizes and outstanding reads during bulk transfer before tuning the
window. The aggregate READ count includes the small-file and stream cases.

## Default writable mount

The [WinFsp benchmark](../tests/integration/mount_windows_test.go) measures reads and
writes on the same writable mount first, then repeats reads on a read-only mount.
The table uses **only writable results**, three Windows x64 Release runs per version
with the same harness. The baseline is 2d46595. Each value is the median of the
corresponding statistic across runs.

| Metric | Before | Forward-only read-ahead and deferred Snappy framing |
| --- | ---: | ---: |
| READs per run | 9,600 | 2,304 |
| 4 KiB p50 ms | 0.919 | 0.943 |
| 256 KiB ifstream p50 / p99 ms | 13.272 / 17.332 | 5.474 / 7.210 |
| 256 KiB ReadFile p50 ms | 3.661 | 3.410 |
| 64 MiB read / write MiB/s | 61.8 / 77.5 | 67.5 / 79.8 |

The main improvement is sequential small reads. The 4 KiB case opens a different
file for each read. Bulk read and write ranges overlap across versions and remain
below the gigabit target. These runs do not isolate the codec's contribution.

For the default writable pipe workload, run the following from a Linux filesystem.

```bash
"$bin/ssho-mount-bench" "$bin/ssho-export" solo-sequential 100
```

The USDT collector counted 2,100 READs for 100 scans of 2 MiB in 4 KiB calls.
The [transfer probe](../tests/mount/probe.cpp) covers another handle writing into
the next page, truncation by path or open, and expiry after an external write.

## Read-only adaptive sequential reads

Three Windows runs after adding read-ahead, using the same mounted workload as above.
The 256 KiB stream case reads through MSVC ifstream in small pieces. It accounts for
the reduction of 7,296 READs across 128 files (64 down to 7 per file).

| Metric | Before | Adaptive |
| --- | ---: | ---: |
| Total READs per run | 8,576 | 1,280 |
| 256 KiB ifstream p50 / p99 ms | 14.366 / 18.113 | 5.251 / 6.408 |
| 256 KiB ReadFile p50 / p99 ms | 3.430 / 4.889 | 3.236 / 3.937 |
| 64 MiB read / write MiB/s | 64.7 / 90.3 | 71.9 / 92.0 |

Bulk reads ranged from 65.0 to 76.3 MiB/s. The change targets small sequential
requests. These runs do not establish a sustained bulk throughput improvement.

On WSL2, run the [pipe benchmark](../tests/benchmarks/mount.cpp) from a Linux filesystem.

```bash
"$bin/ssho-mount-bench" "$bin/ssho-export" solo-ro-sequential 100
```

Each iteration reads 2 MiB in 512 calls of 4 KiB and checks all bytes. The p50 fell
from about 35 ms to 3.53 ms. Client voluntary context switches per iteration fell
from about 1,534 to 63. The [USDT collector](../tools/ssho.bt) counted 2,100 client
READs across 100 iterations. The final window reaches EOF before its requested end.

In separate 500-iteration perf runs at 997 Hz, client memmove accounted for 25.3%
of all user CPU samples with a copy into cache and 15.9% after reusing the evicted
buffer and moving it back. These shares include benchmark work and exporter samples.
They measure CPU distribution, not bytes copied or elapsed time saved.

## Before RPC cutover

Revision c050cc5, windows-x64 Release. The local pipe benchmark ran 100 foreground
operations per case alongside paced 2 MiB reads. Latencies are in milliseconds.
The shipped client used patched libssh with Snappy. These figures are a single
sample run for future comparisons, not acceptance thresholds or WinFsp timings.

| Operation | p50 | p95 | p99 | Background MiB/s |
| --- | ---: | ---: | ---: | ---: |
| stat | 0.0291 | 0.1657 | 13.7021 | 25.81 |
| readdir | 0.0524 | 0.2249 | 8.4658 | 25.35 |
| open-small-read | 0.0762 | 13.9344 | 14.8597 | 31.13 |
| watch-ack | 0.0740 | 0.1732 | 6.5842 | 31.24 |
| watch-change | 62.8283 | 76.9854 | 78.5741 | 31.30 |

Local pre-migration binaries measured 1,806,848 bytes for ssho-mount.exe and
1,684,992 bytes for ssho-export.exe. The exporter also included experimental RPC.

## First production RPC run

Same preset, sample count and paced pipe workload after the client and exporter cutover.
The benchmark now uses the production RPC client. Run the benchmark separately from the
WinFsp integration suite. Percentiles from one short run can vary with scheduling.

| Operation | p50 | p95 | p99 | Background MiB/s |
| --- | ---: | ---: | ---: | ---: |
| stat | 0.0357 | 0.1683 | 13.7432 | 29.79 |
| readdir | 0.0430 | 0.2402 | 10.0625 | 25.03 |
| open-small-read | 0.1100 | 0.6375 | 14.9062 | 33.83 |
| watch-ack | 0.1161 | 0.3870 | 6.5086 | 29.28 |
| watch-change | 63.0289 | 77.8273 | 126.7350 | 31.26 |

The RPC binaries measured 1,808,384 bytes for ssho-mount.exe and 1,671,168 bytes
for ssho-export.exe.

## RPC v2 with a persistent event loop and numeric handles

Same Windows preset and paced pipes. Each column is the median of the corresponding
statistic across three runs of 100 samples per case. The earlier tables each cover one
run. Only the two watch cases use a read-only export. The other cases bypass the
read-only caches. The benchmark does not measure the SSH transport or a kernel mount.

| Operation | p50 | p95 | p99 | Background MiB/s |
| --- | ---: | ---: | ---: | ---: |
| stat | 0.0354 | 0.0986 | 14.0280 | 25.27 |
| readdir | 0.0452 | 0.2692 | 13.7562 | 25.42 |
| open-small-read | 0.0881 | 12.8037 | 16.0501 | 31.64 |
| watch-ack | 0.0833 | 0.1597 | 5.9772 | 31.83 |
| watch-change | 63.2457 | 78.0283 | 124.9670 | 31.30 |

The small-file case still performs OPEN, READ and CLOSE separately. The watch case
pipelines WATCH and LOOKUP. The [carrier test](../tests/mount/stream.cpp)
holds the acknowledgement until the lookup reply arrives. Tail latency varies widely
under background load. For example, watch-change p99 ranged from 79.25 to 125.86 ms.

## Profiling the RPC path on Linux

Set `bin` to the build's bin directory. Run from a writable Linux filesystem.

```bash
for case in solo-stat stat solo-open-small-read open-small-read; do
    "$bin/ssho-mount-bench" "$bin/ssho-export" "$case" 10000
done
perf record --user-callchains -e cpu-clock:u -F 997 --call-graph dwarf -- \
    "$bin/ssho-mount-bench" "$bin/ssho-export" solo-stat 100000
perf report --stdio
```

The solo prefix disables the background download and read pacing. Both modes use local
IPC and bypass SSH and the OS mount driver. Compare latency percentiles separately from
profiling runs. Linux reports client and exporter lifetime resource usage, including setup
and any background work. CPU time and voluntary switches are divided by foreground count.
Peak RSS includes shared pages and buffers. Use heaptrack separately for allocation stacks.
User CPU samples exclude kernel and blocked time. Use the reported context switches even
when perf user-only events report zero switches. On hosts with scheduler tracepoints and
permission, run `perf sched record -- COMMAND` then `perf sched timehist` for wakeup delays.

### Small read profile at 8533057

WSL2 x86-64 Release, 14-byte item, 10,000 iterations per timing run. Temporary steady-clock
probes surrounded the three calls in the benchmark. Times include waiting for the RPC.
The loaded run used the benchmark's paced download at 31.1 MiB/s.

| Call | Solo p50 µs | Solo p99 µs | Loaded p50 µs | Loaded p99 µs |
| --- | ---: | ---: | ---: | ---: |
| open | 65.6 | 139 | 68.1 | 5957 |
| read | 63.6 | 126 | 65.7 | 5941 |
| close | 63.3 | 131 | 65.2 | 5905 |

Separate user CPU recording, 2,416 samples across both processes, zero lost.
Self shares included RPC exchange (3.97%), receive (2.98%), libstdc++ spin (2.90%),
sched_yield (2.28%) and client free (2.11%). These exclude time asleep.

```bash
perf record --user-callchains -e cpu-clock:u -F 2999 --call-graph dwarf,8192 -- \
    "$bin/ssho-mount-bench" "$bin/ssho-export" solo-open-small-read 30000
perf report --stdio --no-children -g none
heaptrack --record-only "$bin/ssho-mount-bench" "$bin/ssho-export" solo-open-small-read 2000
```

Heaptrack runs traced each process separately. For the exporter, preserve stdout for RPC
and route profiler messages to stderr. Repeated stacks per operation below exclude setup.
Bytes are cumulative requests, not live memory. The drive row varied with pool reuse.

| Stack | Allocations/op | Bytes/op |
| --- | ---: | ---: |
| Client exchange via Capy frame allocator | 3 | 1152 |
| Client connection::drive via run_async | 0.51 | 130 |
| Client transfer_window | 2 | 63 |
| Client close strings | 2 | 49 |
| Client open string | 1 | 31 |
| Export session::open including string growth | 3 | 124 |
| Export dispatch string reserve | 1 | 31 |

### RPC v3 small reads

Use `solo-ro-open-small-read` for a read-only export. The original `solo-open-small-read`
still uses a writable export. All measurements below use local IPC on WSL2, without SSH.

Moving task creation inside the Capy launcher removed the repeated 384-byte root frame
allocations. On 2,000 writable iterations Heaptrack counted 17,076 client allocations
before and 11,585 after that change alone. Capy still allocates while warming its pools.

On a read-only export with the launcher fix, 10,000 iterations before merging RPCs gave
163 µs p50 and 360 µs p99 in one run. After merging, the median across three runs was
69 µs p50 and 165 µs p99. Voluntary context switches fell from 15 to 5 per operation
across both processes. The 14-byte read fits entirely in the OPEN payload.

Heaptrack recorded 81,604 client allocations over 20,000 read-only iterations after
merging. Four stacks occurred on every iteration (request, callback, metadata and
handle tracking). Pool allocations included 510 blocks of 512 bytes and 1,020 of 256
bytes in total. With a paced download, tail latency still reached milliseconds.

## Windows end-to-end comparison

The [mounted workload](../tests/benchmarks/mounted.cpp) runs against WinFsp through the
native SSH client, loopback TCP, the Go SSH test server and the real C++ exporter.
See [verification](mount.md#verification) for the command. The fixture uses separate
read-only and writable mounts. It times operations after mounting and checks uploaded
data locally after unmount. Write throughput includes close but no explicit durability
barrier. Setup, verification of the large transfer and unmount are outside the timers.

Each run creates 128 directories with 34 files each. Stat visits one file per directory.
Enumeration visits each directory twice in two passes. The small reads visit 512 distinct
files twice. The 256 KiB cases read separate files in the same directories using MSVC
ifstream and a single ReadFile call respectively. Timings include open and close.
Bulk I/O uses 64 MiB of deterministic pseudorandom data. No cache flush, network delay
or bandwidth cap is applied. The host page cache may be warm even on the first pass.

Windows x64 Release, three runs per configuration. The SFTP and wolfSSH runs alternated.
Each column reports the median of the per-run results. Timings cover the entire path,
so differences between the two production versions alone cannot isolate a library.

| Operation | SFTP c050cc5 | RPC v3 56c57f8 |
| --- | ---: | ---: |
| Stat, ms p50 / p99 | 0.523 / 0.825 | 0.613 / 1.362 |
| Directory, ms p50 / p99 | 0.802 / 1.174 | 0.623 / 1.012 |
| Directory again, ms p50 / p99 | 0.812 / 1.343 | 0.645 / 0.983 |
| 4 KiB, ms p50 / p99 | 0.682 / 1.253 | 0.577 / 1.321 |
| 4 KiB again, ms p50 / p99 | 0.506 / 0.855 | 0.346 / 0.636 |
| 256 KiB ifstream, ms p50 / p99 | 10.775 / 13.912 | 12.733 / 16.284 |
| 256 KiB ReadFile, ms p50 / p99 | 2.346 / 3.464 | 3.180 / 4.141 |
| 64 MiB read, MiB/s | 171.1 | 56.9 |
| 64 MiB write, MiB/s | 126.9 | 91.5 |

Both versions used the same C++ workload executable and their own SSH test launchers.
The older test harness received the benchmark entry point and a READ counter. Both
read mounts issued 1,409 OPEN requests, with 9,600 READs on SFTP and 8,576 on RPC.
The saved 1,024 requests match the two passes over 512 small files. The benefit did
not extend to larger files. These results do not cover WAN latency or packet loss.
