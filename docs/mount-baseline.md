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
