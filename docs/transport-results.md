# Transport optimization results

Remote `cp`, `mount` and `lf` now use standard Snappy framing by default. S2 fast looks for
repeated bytes in each available block. Short file writes below 256 bytes bypass the encoder.
Incompressible blocks carry their original bytes and a checksum. `--no-compress` selects plain
SFTP. The receiver still verifies the staged upload with SHA-256 before publishing it.

Remote PTY output and `go` stdout also default to compression. Each write goes out immediately.
An available block of 256–8,192 bytes earns a compressed record only if it saves at least eight
bytes including framing. A short prompt usually travels verbatim. Separate stderr, keyboard
input, approvals, notifications, listener inventories, ping, and TCP/UDP payloads use their
existing protocols. Deployment uses the server's standard SSH and SFTP facilities.
[Transport boundaries](network.md) ·
[Snappy framing](https://github.com/google/snappy/blob/main/framing_format.txt)

## Windows file transfers

The same final binary ran with compression off and on. Values below are **off → on** over
a 20 Mbit/s carrier to Windows 11 OpenSSH 9.5. A Linux client copied files or mounted the remote
directory with FUSE direct I/O. Each row covers ten paired rounds with varied order, a 2 MiB upload
and download per pair. Throughput uses logical bytes. CPU sums the client, file agent and both SSH
workers per logical GiB. Windows CPU advances in 15.625 ms ticks.

| Path | Payload | MiB/s | File p95 (ms) | CPU (s/GiB) |
| --- | --- | ---: | ---: | ---: |
| `cp` | text | 2.35 → 3.60 | 856 → 561 | 23.9 → 25.5 |
| `cp` | mixed | 2.35 → 2.79 | 854 → 718 | 25.6 → 24.2 |
| `cp` | ZIP | 2.35 → 2.35 | 856 → 855 | 28.4 → 27.9 |
| `mount` | text | 2.34 → 3.61 | 860 → 559 | 29.3 → 23.2 |
| `mount` | mixed | 2.35 → 2.80 | 858 → 851 | 31.6 → 24.7 |
| `mount` | ZIP | 2.35 → 2.35 | 860 → 862 | 31.9 → 28.3 |

On the uncapped route, text copied at 22.0 → 31.4 MiB/s and ZIP at 16.4 → 16.3 MiB/s.
For the native mount, text reached 11.1 → 12.2 MiB/s and ZIP 10.5 → 10.4 MiB/s.
On the capped ZIP copy, the Windows agent used 23.4 → 24.5 billion CPU cycles/GiB.
Plain SFTP is a useful option on a CPU-bound endpoint handling compressed data.

## Other measured choices

- **Encoder.** Across 1,566 checksum-verified samples in 21 groups (406 MB), ten Linux
  replays reduced encoder CPU from 1.13 to 1.03 s/GiB versus stock Snappy. Framed size went
  from 60.7% to 60.3%. On Windows, stock → S2 fast took 2.83 → 2.17 CPU s/GiB for
  English and 0.12 → 0.17 for ZIP. Stock packed English more tightly. Estimating before
  S2 fast produced the same bytes and raised Linux English encoder CPU from 2.31 to 4.40 s/GiB.
- **Terminal.** In real Windows ConPTY over SSH at 10 Mbit/s, a 71 KiB log burst took
  73.7 → 32.2 ms. Key echo under load fell from 61.0 to 21.2 ms p95. Idle echo was
  16.6 → 16.4 ms p95. High-entropy Base64 bursts took 74.6 → 74.4 ms. Each condition
  had ten paired runs with 160 loaded and 300 idle probes per arm. Linux PTY and 42
  recorded traces also round-tripped byte for byte.
- **Receiving output.** Ten paired in-memory runs per OS measured the terminal and stdout reader.
  Reading four 8 KiB binary records into a 32 KiB buffer took 1.11 → 0.78 µs on Linux and
  1.56 → 1.31 µs on Windows 11. Allocations per read fell from four to zero. The first 8 KiB
  log record in a new reader allocated 20,708 → 12,496 bytes. A first prompt used 4,320 → 4,304
  bytes. A 127-byte Windows log read took 25.3 → 25.8 ns. SSH and rendering were outside the timer.
- **Program stdout.** A real Linux SSHore command returned 2 MiB of text in 925 → 710 ms
  over a 20 Mbit/s TCP relay. ZIP took 925 ms in both modes. Uncapped loopback commands
  took about 82 ms either way. These times include login and process startup.
- **Flow control.** At 100 Mbit/s and a modeled 20 ms RTT, a 512 KiB stream window
  raised bulk throughput from 2.77 to 10.78 MiB/s versus 64 KiB. Competing echo p95
  rose from 23.9 to 38.1 ms. A 1 MiB window reached 11.02 MiB/s and 67.1 ms.
  The 32 KiB frame and 4 MiB total receive budget stay in place. Extra UDP read
  buffering raised CPU for 1,200-byte packets even though it halved stream reads.
- **File I/O.** Sized the writer for one 64 KiB file packet plus headers at a cost of
  about 60 KiB extra per compressed stream versus the 4 KiB prototype. A 4 KiB ZIP
  packet took one underlying write instead of two. Reusing a 32 KiB work buffer for
  SHA verification cut allocated bytes per repeated 256-byte file check from 33,008 to 258.
- **SSH.** Twelve paired cipher trials favored hardware AES-GCM on both platforms.
  With Linux AES acceleration disabled, ChaCha20-Poly1305 reached 418 MiB/s versus
  68 MiB/s for AES-128-GCM. The amd64 default follows hardware support and honors
  explicit cipher order. Host certificate policy, private-key permissions and Windows
  key installation were tightened. Ping uses an authenticated SSH request on the open connection.
- **Browser and archives.** On Windows, moving 80 times among 16,384 sibling directories
  took 76.4 → 1.08 ms. Deep ZIP indexing took 23.6 → 4.19 ms. Indexing a TAR with 320
  small files took 11 SFTP reads versus 962, at the cost of reading 329 KB versus 278 KB.
  The main picker function shrank from 466 to 358 lines. Separating directory loading added
  34 lines across its two files. Native testing also fixed a UNC collision on a second drive mount.

## Evidence

Baseline `1dbc7b7`. All 1,920 timed file transfers across the four matrices passed
SHA-256 checks. The Linux OpenSSH/FUSE suite and isolated Windows ConPTY and WinFsp
scenarios passed. The structure review catalogued all 429 baseline files, with 14 iterations
on the selected hotspots. The local experiment bundles retain runner sources, round-by-round
timings, CPU, hashes, and the decisions made in each iteration.

The Windows Server 2025 WSL 1 fixture intermittently reported a missing destination
immediately after a successful download, including on an earlier revision. A separate
Windows 11 WSL 1 fixture read back 120 raw and 120 compressed downloads from the native
Windows file agent. The WSL 1 failure was not traced to a cause before the fixture was retired.
The [native copy test](../tests/integration/copy_windows_host_test.go) checks the published files.

| Local bundle under `~/Documents` | Contents |
| --- | --- |
| `sshore-transport-oBGYuswL/measurements.zip` | File, codec, PTY, CLI, mux, UDP and SHA comparisons |
| `sshore-transport-oBGYuswL/output-reader.zip` | Terminal and stdout reader benchmarks and samples |
| `ssh-cipher-o81kLyBO/ssh-measurements.zip` | SSH trust, crypto, ping and key-inventory checks |
| `sshore-structure-Vcuo7I5m/迭代.md` | Structure decisions, platform measurements and coverage |
