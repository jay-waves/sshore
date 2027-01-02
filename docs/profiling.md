# Profiling native workers

Regular Windows builds use the shared summary and
[WinFsp end-to-end checks](../BUILD.md#mount-verification). Use Linux for eBPF, perf and Heaptrack.

## Development probes

The [development presets](../BUILD.md#benchmarks-and-profiling) use Release with `SSHO_TRACE=ON`.
The `release` and `ci` presets disable probes. Probe selection is independent of debug symbols.
Windows ETW and Linux USDT use the same [stage numbers](../common/probes.hpp).

### Windows ETW

Run the development worker from `target/windows-x64/bin` between start and stop.
Use an account with ETW session permissions. Always stop the session when done.

```sh
logman.exe start ssho-debug -p '{70627cb1-53dd-42d8-b6d7-0e1ae9043066}' 0xf 5 -o worker.etl -ets
logman.exe stop ssho-debug -ets
tracerpt.exe worker.etl -o worker.xml -of XML -lr
```

The `ssho.Worker` provider emits `Worker` events. Select keywords by bitmask.
Use 0x1 for shoreFS and export, 0x2 for SSH and Yamux, 0x4 for TCP and UDP relay,
or 0x8 for UDP queue and drop samples. The session includes all matching processes.
Filter by PID. Phase 0 begins an interval, 1 ends it and 2 records a sample.
Pair intervals by PID, Stage, Operation and Id. Value holds the byte count or sample value.

## Shared summary

Set `SSHO_PROFILE=1` in the environment of the worker being measured. On normal exit
ssho-mount, ssho-export, ssho-capture and ssho-forward each emit one JSON line with
type `worker_profile` on stderr. This works with a regular build. There are no per-I/O
timers in this summary. Wall time starts after argument parsing. User and system CPU
time and peak resident memory cover the process lifetime, including startup. Windows
reports peak working set. Forced termination may skip this line.

Scope the variable to the desired worker. Remote workers need their own environment.

## Linux eBPF

Use the [Linux USDT build](../BUILD.md#benchmarks-and-profiling) and install bpftrace.

Attach to one running worker. Replace the example PID and stop with Ctrl-C to print
the aggregates. Use a host with BPF and uprobes, and kernel headers if required by
your bpftrace build. The collector was tested with bpftrace 0.24.2.

```sh
pid=12345
sudo bpftrace -p "$pid" tools/ssho.bt
```

The [collector](../tools/ssho.bt) reports starts, bytes and completed latency histograms
in microseconds by group and operation. It pairs events by PID, group, operation and request
or stream ID across thread changes. There is one reader and writer per transport. The transport
probes use zero as ID. Paths, addresses, credentials and payloads are never collected.

| Group | Operation | Interval | Begin / end bytes |
| --- | --- | --- | --- |
| 1 | [RPC opcode](../mount/sfs.hpp) | Client send to final reply consumed | Request / final frame |
| 2 | RPC opcode | Export request parsed to final write, including queueing | Request / final frame |
| 3 | 0 read, 1 write | Async SSH retry wait, including timer delays | Requested / zero |
| 4 | 0 read, 1 write | Yamux frame I/O, including time idle on read | Write size or zero / frame size |
| 5 | 0 to Yamux, 1 to socket | TCP relay write including flow control | Payload bytes |
| 6 | 0 to Yamux, 1 to socket | UDP relay write including flow control | Datagram payload bytes |

The capture worker also emits `sample` events. Stage 7 reports queue depth after enqueue.
Stage 8 reports dropped payload bytes by reason (0 expired, 1 oldest evicted,
2 queue full, 3 flow limit). Samples use ID zero. Collect separately on Linux with

```sh
sudo bpftrace -p "$pid" -e 'usdt:*:ssho:sample { @values[arg0, arg1] = hist(arg3); }'
```

LIST page sizes are excluded from final-frame bytes. A wait can overlap the enclosing
RPC or Yamux operation. Do not add the durations. A failed or interrupted operation may
lack an end event. Unmatched starts are discarded when tracing stops. The histogram
includes wall time across coroutine suspension. Use perf for on-CPU samples and
Heaptrack for allocation stacks. Recheck throughput with the `release` preset.

### Mounted filesystem workload

[TestMountedWorkload](../tests/integration/mount_native_test.go) runs the same
[generated tree](../tests/benchmarks/mountfs/workload.go) through FUSE or WinFsp.
It includes three passes over 100 names, concurrent reads, write denials, exclusive
create, append, truncate and replacement with a live handle on the moved file.
The test logs RPC counts without a system profiler. Set `SSHO_TEST_MOUNT` to the built
mount worker and keep the exporter beside it.

On Linux, build `integration-local` and run the following commands in separate terminals
from the repository root. Wait for bpftrace to attach before starting the test.

```sh
sudo bpftrace tests/benchmarks/mount.bt
```

```sh
bin="$PWD/target/linux-x64/bin"
SSHO_TEST_MOUNT="$bin/ssho-mount" "$bin/integration.test" -test.v -test.run='^TestMountedWorkload$'
```

Stop the [collector](../tests/benchmarks/mount.bt) with Ctrl-C. It observes all processes
using those worker binaries. Compare client and server counts by opcode without adding them
together. A batch may carry several requests. The last key of `@fs` is true on the exporter
dispatch thread and false on other threads. Resolve raw worker stack addresses while the
matching binaries are available, for example with `addr2line -Cfe "$bin/ssho-mount" 0xADDRESS`.
Optimized builds can omit frames. The two processes and coroutine suspensions separate
the stacks, so use the existing USDT tags to correlate individual requests.

### Inspecting coroutine call paths

Sample the worker while the benchmark runs. Stop collection before the worker exits so
bpftrace can resolve its symbols. Use a build with frame pointers for deeper user stacks.

```sh
sudo bpftrace -e "profile:hz:497 /pid == $pid/ { @[ustack(24)] = count(); }"
```

A sample shows the running stack. A suspended coroutine can resume on a different stack.
Use the USDT operation IDs above to follow work across suspensions. Check coroutine symbols
with `nm -C` and use Heaptrack to measure allocations.

- [Mount](../mount/mount_loop.hpp) schedules each RPC batch or event read. The RPC codec
  completes frames and the pipe adapter issues individual descriptor operations.
- [Tunnel](../tunnel/tunnel_loop.hpp) runs the multiplexer and local service together.
  The [relay](../tunnel/tunnel_relay.hpp) completes each payload write to a logical stream.
  [Yamux](../common/yamux_io.hpp) separately writes framed data to the physical transport.
  Flow control can split a payload across frames, so both write loops are needed.

## Tunnel workers

Build the [native tunnel benchmark](benchmark.md#native-ssh-tunnel) in the development tree
with `cmake --build --preset linux-x64 --target ssho-tunnel-bench`.
Both endpoints run in one process. Run one collector at a time.

```sh
target/linux-x64/bin/ssho-tunnel-bench tcp/1200 30000 &
pid=$!
sudo bpftrace -p "$pid" tools/ssho.bt
perf record -e cpu-clock:u -F 999 -o tunnel.data -- target/linux-x64/bin/ssho-tunnel-bench bulk/upload 10000
perf report -i tunnel.data --stdio
```

Use groups 3–5 for SSH waits, Yamux and TCP relay writes. Stream IDs are shared by both
ends in this benchmark. A successful Yamux write queues data for transport. Use the
benchmark's round-trip times to include delivery. Repeat with tracing detached.

For capture and UDP relay probes, attach to the corresponding development worker instead.
Profiling the capture worker may require elevated permissions because of its file capabilities.
