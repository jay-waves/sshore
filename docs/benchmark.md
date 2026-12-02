# Transport performance

## File transfers

On a 20 Mbit/s link, [transparent compression](network.md#transparent-compression) raised text
throughput by about 54%, mixed data by about 19%, and left ZIP throughput unchanged.

A Linux client copied files or mounted them with FUSE direct I/O against Windows 11 OpenSSH 9.5.
Each row covers ten paired rounds with the same binary, varying the order of compression off
and on. Each pair included a 2 MiB upload and download. CPU sums the client, file agent and
both SSH workers per logical GiB. Windows was the file server throughout.

| Operation | Payload | MiB/s, off → on | File p95 ms, off → on | CPU s/GiB, off → on |
| --- | --- | ---: | ---: | ---: |
| `cp` | text | 2.35 → 3.60 | 856 → 561 | 23.9 → 25.5 |
| `cp` | mixed | 2.35 → 2.79 | 854 → 718 | 25.6 → 24.2 |
| `cp` | ZIP | 2.35 → 2.35 | 856 → 855 | 28.4 → 27.9 |
| `mount` | text | 2.34 → 3.61 | 860 → 559 | 29.3 → 23.2 |
| `mount` | mixed | 2.35 → 2.80 | 858 → 851 | 31.6 → 24.7 |
| `mount` | ZIP | 2.35 → 2.35 | 860 → 862 | 31.9 → 28.3 |

On the uncapped route, text copy throughput rose from 22.0 to 31.4 MiB/s and ZIP stayed near
16 MiB/s. All 1,920 timed transfers across the file benchmarks passed SHA-256 verification.

### Recursive copy over a high-latency link

Two Linux accounts used OpenSSH over loopback with 20 ms added in each direction. Times are
medians of three complete `cp -r` commands, including SSH login, with the release already deployed.
Each file contained 25 bytes. The baseline copied one directory entry at a time.

| Operation | Before | After |
| --- | ---: | ---: |
| Retry 1,000 matching files | 41.93 s | 3.14 s |
| Check 2 matching files in a directory of 20,000 | 0.58 s | 0.54 s |
| Upload 64 new files | 19.73 s | 1.74 s |
| Download 64 new files | 10.89 s | 1.17 s |

The download used 43 KB of SSH traffic in both directions combined, down from 615 KB.
See the [copy I/O policy](sftp.md#copy-io).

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

## Mount change notifications

Under 32 concurrent readers on paced Linux loopback TCP, moving directory watches from a
separate smux stream into SFTP raised subscription p95 from 2.3 to 36.9 ms. An established
watch delivered a host-side change in 52.1 → 55.0 ms p95, with bulk throughput of
27.7 → 27.5 MiB/s during that test. Values are medians of three 20-operation runs.
Subscriptions now queue alongside file requests. Idle watches occupy no request slots.
See the [mount benchmark](mount.md#benchmarks).

## Transport choices

- **File encoder.** Across 406 MB of samples on Linux, S2 fast reduced encoder CPU from
  1.13 to 1.03 s/GiB versus stock Snappy and produced slightly smaller frames. An earlier
  trial that tracked each open file to skip compression attempts found almost identical
  capped download rates with and without tracking (2.85 and 2.84 MiB/s).
- **Stream window.** At 100 Mbit/s with a modeled 20 ms round trip, increasing the window
  from 64 to 512 KiB raised bulk throughput from 2.77 to 10.78 MiB/s. Doubling it again
  reached only 11.02 MiB/s while competing echo p95 rose from 38.1 to 67.1 ms.
  This tradeoff motivated the 512 KiB window.
- **SSH cipher.** Paired Linux and Windows tests favored AES-GCM with hardware acceleration.
  With AES acceleration disabled on Linux, ChaCha20-Poly1305 reached 418 MiB/s versus
  68 MiB/s for AES-128-GCM. The amd64 default follows hardware support.

The original transport benchmarks used baseline `1dbc7b7`. The main local results bundle is
`~/Documents/sshore-transport-oBGYuswL/measurements.zip`. See [network protocols](network.md)
and [session behavior](sessions.md) for the corresponding runtime rules.
