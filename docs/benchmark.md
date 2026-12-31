# Transport performance

## Native SSH tunnel

The [C++ benchmark](../tests/benchmarks/tunnel.cpp) runs both wolfSSH endpoints on one
Corosio event loop. They use a loopback TCP connection, wolfSSL's test host key and the
production SSH algorithms, channel adapter and Yamux streams. No daemon, installed worker,
external SSH server, packet capture or elevated privileges are required.

```sh
cmake --build --preset windows-x64 --target benchmark-tunnel
# Or on Linux
cmake --build --preset linux-x64 --target benchmark-tunnel
```

The target first runs `channel/check` with a 128 KiB SSH window and 32 KiB TCP send buffers.
It checks timeout recovery, rekeying, simultaneous transfers in both directions and cancellation
of a blocked reader and writer. It then runs the standard cases and a separate
`bulk/backpressure` upload with 32 KiB TCP send buffers, using 300 ms per case after warm-up.
To select a case and duration,
run `ssho-tunnel-bench bulk/upload 2000` from the build's `bin` directory. The last argument
is milliseconds per case (1–65535).

- `tcp/{64,1200,65507}` measures a round trip through two TCP loopback connections,
  both [relay pumps](../tunnel/tunnel_relay.hpp), Yamux and SSH.
- `bulk/upload` and `bulk/download` use the same path for one-way 1 MiB transfers from
  client to server and server to client respectively. The sender submits the entire transfer
  to a single `capy::write` call.
- `bulk/upload-64k` and `bulk/download-64k` submit the same 1 MiB in sixteen sequential
  64 KiB writes. Only the benchmark sender changes. Compare these cases to isolate the
  effect of local TCP backpressure on the shared event loop. Both cases time the full
  transfer and validate the same bytes.
- `udp/{64,1200,65507}` and `quic/{64,1200,65507}` measure round trips from datagram framing
  through Yamux and SSH. QUIC applies the lossy write policy. These cases exclude UDP
  sockets, capture queues, QUIC handshakes and congestion control. A missing reply fails
  the run instead of contributing a latency sample.

Each timed transfer checks the sequence and payload. MB/s counts both directions for round
trips. Percentiles are in microseconds. Compare runs of the same harness on the same host.
The former Go benchmark ran separate processes and measured a different path. See
[profiling](profiling.md#tunnel-workers) for Linux sampling.

## Mount file data

On a 20 Mbit/s link, the former SFTP compression raised text
throughput by about 54%, mixed data by about 19%, and left ZIP throughput unchanged.
A Linux client mounted a Windows 11 OpenSSH 9.5 server with FUSE. Each row covers ten paired
rounds with the same binary, varying compression off and on. Each pair included a 2 MiB read
and write. CPU sums the client, file agent and both SSH workers per logical GiB.

| Payload | MiB/s, off → on | File p95 ms, off → on | CPU s/GiB, off → on |
| --- | ---: | ---: | ---: |
| text | 2.34 → 3.61 | 860 → 559 | 29.3 → 23.2 |
| mixed | 2.35 → 2.80 | 858 → 851 | 31.6 → 24.7 |
| ZIP | 2.35 → 2.35 | 860 → 862 | 31.9 → 28.3 |

## Interactive output

Ten paired runs measured the effect of output compression on Windows ConPTY over 10 Mbit/s SSH.

| Measure | Compression off | Compression on |
| --- | ---: | ---: |
| 71 KiB log burst | 73.7 ms | 32.2 ms |
| Key echo during output, p95 | 61.0 ms | 21.2 ms |
| Idle key echo, p95 | 16.6 ms | 16.4 ms |
| High-entropy Base64 burst | 74.6 ms | 74.4 ms |

Across 42 Linux PTY captures, a 256-byte cutoff saved 2.03% of stream bytes. Raising it to
1 KiB saved 0.71%. For program stdout, a Linux command returning 2 MiB of text over a
20 Mbit/s relay finished in 925 → 710 ms, including login and startup. ZIP took 925 ms either way.

## Native mount scheduling and notifications

WSL2 Linux 6.18, x86-64 Release, local pipes. Medians of three runs before and after
reusing READ reply buffers, reducing the contended read budget to 128 KiB and switching
Linux watches to event-driven delivery. The paced tests share a 31.25 MiB/s receive budget.

| Scenario | Samples/run | Foreground p99 ms, before → after | Background MiB/s, before → after |
| --- | ---: | ---: | ---: |
| stat | 5000 | 5.87 → 1.53 | 30.5 → 30.9 |
| readdir | 5000 | 5.80 → 1.71 | 31.0 → 28.5 |
| open-small-read | 5000 | 6.75 → 2.81 | 30.9 → 30.6 |
| watch-ack | 100 | 5.69 → 1.81 | 22.8 → 26.5 |
| watch-change | 100 | 64.24 → 4.30 | 31.3 → 30.4 |

Short runs count only completed 2 MiB downloads, making their rates sensitive to timing.
The first interactive call can still wait for an already submitted batch.
For unpaced throughput, run `./ssho-mount-bench ./ssho-export solo-sequential 600`.
Each sample reads and verifies 2 MiB in 4 KiB calls. Median mean time fell from 3.60 to
2.77 ms per sample (556 → 723 MiB/s). Export CPU fell from 1582 to 776 µs per sample.
These measurements exclude SSH and kernel filesystem adapters.

### Shared export event loop

The following WSL2 runs compare the previous threaded exporter with the shared Corosio
loop. Both use the reply buffer and scheduling changes above. Each rate is the median
of three runs. Both scenarios verify the returned data. Use the foreground `read-MiB/s`
field for these runs. The background `bulk-MiB/s` field is zero in solo mode.

| Scenario | Samples/run | Previous MiB/s | Shared loop MiB/s |
| --- | ---: | ---: | ---: |
| `solo-bulk`, one 2 MiB call | 600 | 2185 | 2363 |
| `solo-sequential`, 512 calls of 4 KiB | 800 | 721 | 695 |

The sequential test reached 572 MiB/s before either round of changes. The shared loop
adds a handoff from disk workers to the connection executor. Faster prefetch growth
recovered part of the small-read loss. The 2 MiB test improved p99 from 1.54 to 1.27 ms.
These local results do not measure network or FUSE throughput.

## Mount change notifications

On Windows x64, replacing the 50 ms directory scan with thread pool I/O callbacks reduced
end-to-end change detection p95 from 76.9 to 16.4 ms in `solo-watch-change` and from
81.4 to 16.5 ms in `watch-change` with a paced download. Each comparison used one run of
100 samples per version. The probe retries stat after a 2 ms sleep, so the figures include
the Windows scheduler and client-side detection delay.

After configuring the platform preset, run the native mount benchmarks with
`cmake --build --preset windows-x64 --target benchmark-mount` or use the `linux-x64` preset.
The target builds both C++ executables and runs five scenarios with 100 samples each.
Set `-DSSHO_MOUNT_SAMPLES=20` at configure time for a shorter run.

To run one scenario from the build's `bin` directory, use
`./ssho-mount-bench ./ssho-export stat 100`. The scenarios are `stat`, `readdir`,
`open-small-read`, `watch-ack` and `watch-change`. Each measures foreground latency during a
background download on the same session. The client budgets 2 ms per 64 KiB received.
Bulk throughput counts completed application reads. The former Go baseline used 32 readers
and counted wire bytes, so the two series are not directly comparable.

The following historical measurements predate the native worker.

Under 32 concurrent readers on paced Linux loopback TCP, moving directory watches from a
separate smux stream into SFTP raised subscription p95 from 2.3 to 36.9 ms. An established
watch delivered a host-side change in 52.1 → 55.0 ms p95, with bulk throughput of
27.7 → 27.5 MiB/s during that test. Values are medians of three 20-operation runs.
Subscriptions now queue alongside file requests. Idle watches occupy no request slots.
See the [mount benchmark](mount.md#benchmarks).

## Raw TCP loopback

Run `cmake --build --preset windows-x64 --target benchmark-loopback` or use `linux-x64`.
The [native baseline](../tests/benchmarks/loopback.cpp) reuses one IPv4 loopback connection.
Each timed round sends 4 MiB in 32 KiB writes and waits for the receiver to drain it.
The benchmark reports ns/op and decimal MB/s over at least one second.

### Windows and WSL2 comparison

On one x64 host with Release builds and Tracy disabled, the raw loopback test reached
629 MB/s on Windows and 11,311 MB/s inside WSL2. A separate blocking socket test with
32 KiB writes and reads reproduced the gap without Corosio or SSH. The native Windows
loopback process spent 0.95 CPU seconds in the kernel during one second of transfer.
This comparison includes the local TCP stacks and scheduling. It cannot predict throughput
between two physical hosts or identify a specific driver.

The following Windows runs alternated old and new executables on the same host. Tunnel
rows show medians of four 900 ms runs per version. The [SSH adapter](../common/ssh_channel_stream.hpp)
packs a frame header with just enough payload to leave whole 32 KiB packets for direct writes.
The mount rows compare five runs per exporter with the same client. The Windows
[stdio writer](../common/stdio_stream.hpp) retains one completed write buffer per stream.

| Case | Before | After |
| --- | ---: | ---: |
| Tunnel UDP 65507, MB/s | 302 | 329 |
| Tunnel TCP 65507, MB/s | 153 | 164 |
| Tunnel upload, MB/s | 113 | 118 |
| Tunnel download, MB/s | 109 | 114 |
| Mount solo-bulk, 80 reads, MiB/s | 1123 | 1497 |
| Mount solo-stat, 6000 calls, p50 µs | 44.2 | 44.2 |

Bulk tunnel rates varied considerably between runs. Repeat paired measurements on the
target host before attributing a small difference to packet packing.

## SSH microbenchmarks

The [loopback benchmarks](../tests/benchmarks/ssh_test.go) measure handshake reads and
channel echo latency and allocations.

```sh
go test ./tests/benchmarks -run '^$' -bench '^BenchmarkSSH' -benchmem
```

## Historical comparisons

- **Stream window.** At 100 Mbit/s with a modeled 20 ms round trip, increasing the window
  from 64 to 512 KiB raised bulk throughput from 2.77 to 10.78 MiB/s. Doubling it again
  reached only 11.02 MiB/s while competing echo p95 rose from 38.1 to 67.1 ms.
- **SSH cipher.** Paired Linux and Windows tests favored AES-GCM with hardware acceleration.
  With AES acceleration disabled on Linux, ChaCha20-Poly1305 reached 418 MiB/s versus
  68 MiB/s for AES-128-GCM.

The original transport benchmarks used baseline `1dbc7b7`.
