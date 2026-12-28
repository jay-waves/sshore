# Profiling native workers

Use Linux for detailed tuning. Use Windows for the shared summary and
[WinFsp end-to-end checks](mount.md#verification). Keep detailed probes out of Windows
builds. Preserve existing business counters such as mount and export `--stats`.

## Shared summary

Set `SSHO_PROFILE=1` in the environment of the worker being measured. On normal exit
ssho-mount, ssho-export, ssho-capture and ssho-forward each emit one JSON line with
type `worker_profile` on stderr. This works with a regular build. There are no per-I/O
timers in this summary. Wall time starts after argument parsing. User and system CPU
time and peak resident memory cover the process lifetime, including startup. Windows
reports peak working set. Forced termination may skip this line.

Scope the variable to the desired worker. With `--stats` enabled the summary is an
additional record. Do not enable it globally for tests expecting a single JSON object.
Remote processes need their own environment.

## Linux eBPF

Install bpftrace and the development package providing `sys/sdt.h` (Fedora
`systemtap-sdt-devel`, Debian `systemtap-sdt-dev`). Build with the default-off
`SSHO_USDT` option. No tracing daemon or BPF privileges are needed by the probes.
Packet capture in the tunnel has its own independent requirements.

```sh
cmake --preset linux-x64 -DSSHO_USDT=ON
cmake --build --preset linux-x64 --target ssho-mount ssho-export ssho-capture ssho-forward
```

Attach to one running worker. Replace the example PID and stop with Ctrl-C to print
the aggregates. Use a host with BPF and uprobes, and kernel headers if required by
your bpftrace build. The collector was tested with bpftrace 0.24.2.

```sh
pid=12345
sudo bpftrace -p "$pid" tools/ssho.bt
```

The [collector](../tools/ssho.bt) reports starts, bytes and completed latency histograms
in microseconds by group and operation. It pairs events by PID, group, operation and RPC
ID across thread changes. There is one reader and writer per transport. The transport
probes use zero as ID. Paths, addresses, credentials and payloads are never collected.

| Group | Operation | Interval | Begin / end bytes |
| --- | --- | --- | --- |
| 1 | [RPC opcode](../mount/fs_rpc.hpp) | Client send to final reply consumed | Request / final frame |
| 2 | RPC opcode | Export request parsed to final write, including queueing | Request / final frame |
| 3 | 0 read, 1 write | Async SSH retry wait, including timer delays | Requested / zero |
| 4 | 0 read, 1 write | Yamux frame I/O, including time idle on read | Write size or zero / frame size |

LIST page sizes are excluded from final-frame bytes. A wait can overlap the enclosing
RPC or Yamux operation. Do not add the durations. A failed or interrupted operation may
lack an end event. Unmatched starts are discarded when tracing stops. The histogram
includes wall time across coroutine suspension. Use perf for on-CPU samples and
Heaptrack for allocation stacks. Recheck throughput with the collector detached.
