# Transport performance

## UDP profiles

[Native datagram tests](../tests/tunnel/datagram.cpp) cover setup and expiry.
The following measurements were taken with the earlier Go tunnel implementation.
The queue benchmark offers bursts of 64 datagrams. With a stalled writer, 48 arrivals
were dropped and the remaining 16 expired after a 20 ms pause. The next enqueue succeeded.

A separate Windows amd64 experiment used quic-go v0.66.0 with a 1,452-byte initial
packet and a 1 MiB unidirectional stream. The client silently discarded every Nth
outgoing datagram before the mux. All nine transfers matched the original bytes.

| Injected loss | Median handshake through receipt (3 runs) |
| --- | ---: |
| None | 11.0 ms |
| Every 50th packet | 31.1 ms |
| Every 20th packet | 56.7 ms |

These local measurements exclude SSH encryption, OS capture and WAN delay. Loss on
the outer TCP connection would cause retransmission and head-of-line blocking.

## Tunnels and port forwarding

The `o0.13.9` code was tested on Fedora with an Alpine OpenSSH fixture on the same
machine. The benchmark enabled the old port-forward CLI in a temporary build so
both paths used the same binary, SSH server and loopback service. Traffic was
measured in alternating order with no added network delay.

The table shows the 128 MiB run with six transfers per direction, 150 first-response
samples per protocol and 1,200 established-flow samples per protocol. Two 32 MiB
runs produced similar results.

| Measure | Port forward | TUN import |
| --- | ---: | ---: |
| TCP upload, median MiB/s | 462 | 295 |
| TCP download, median MiB/s | 414 | 175 |
| TCP connect through first reply, p95 ms | 0.403 | 0.611 |
| Established TCP round trip, p95 ms | 0.119 | 0.181 |
| First UDP request and reply, p95 ms | 0.436 | 0.512 |
| Established UDP round trip, p95 ms | 0.137 | 0.166 |
| Startup to ready, ms | 104 per mapping | 135 per host |

TCP upload was 36% slower and download was 58% slower through TUN in the 128 MiB
run. The established TCP p95 difference was 0.062 ms, and established UDP differed
by 0.029 ms. Each path returned all 4,050 sequential 64-byte UDP probes across
the three runs. A TUN import exposes multiple TCP and UDP ports on one virtual
address. The forward startup measurement covers one port and protocol. These
results cover same-machine Linux traffic. WAN, Windows and concurrent load were
outside the test.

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
