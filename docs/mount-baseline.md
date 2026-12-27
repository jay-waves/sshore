# Windows mount baseline before RPC cutover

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
pipelines WATCH and LOOKUP. The [carrier test](../tests/integration/mount_watch_test.go)
holds the acknowledgement until the lookup reply arrives. Tail latency varies widely
under background load. For example, watch-change p99 ranged from 79.25 to 125.86 ms.

## Profiling the RPC path on Linux

Set `bin` to the build's bin directory. Run from a writable Linux filesystem.

```bash
for case in solo-stat stat solo-open-small-read open-small-read; do
    "$bin/ssho-mount-bench" "$bin/ssho-export" "$case" 10000
done
perf record -e cpu-clock:u -F 997 --call-graph dwarf -- \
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
