# Compression experiment handoff

Baseline checkout: `5fab770`. Mount compression is opt-in. Both peers negotiate Snappy on
the SFTP data stream; notifications have their own stream. The checked-in implementation
tries every block, up to 64 KiB, and sends raw data if Snappy saves less than about 12.5%.
The experiments below have not changed the shipping PTY or mount protocol.

## Candidate for sequential mount traffic

Track each open file handle separately at the sender (client for writes, agent for reads).
Reset history on a discontinuous offset and discard it on close. After two consecutive
unprofitable probes, skip up to 15 blocks. Sample four 16-byte windows across each block.
Reprobe immediately when the sum of absolute differences across the five normalized
sample features exceeds 0.4 compared with the last probe. The reproducible reference is
mode 6 in `policy.go` in the corpus bundle below. Output remains ordinary Snappy framing.

| Sequential 64 KiB blocks, 1,560 natural files, 287 MB | Skipped trials | Extra framed bytes¹ | Encoder time² |
| --- | ---: | ---: | ---: |
| Try every block | 0 | 0 | 388 ms |
| Fixed skip window | 538 | 4.27 MB | 366 ms |
| Skip with content-change detection | 363 | 214 KB | 378 ms |

¹ Relative to trying every block. ² Sum of group medians on resident data, excluding network I/O.

- Only 27 files triggered skips. 1,454 files fit in two blocks. Randomizing 64 KiB offsets
  left only three skipped trials. Do not extrapolate these savings to metadata operations.
- The 68 MB distribution ZIP skipped 966 of 1,041 trials with identical framed size.
  A Chrome locale resource grew 24% against the baseline; at a paced 100 Mbps its SSH
  completion time rose from 28.3 to 34.1 ms. There is no guarantee of a net win.
- A GPU-trained MLP with per-handle feedback missed 404 KB on a separate 90-long-file set;
  the content-change rule missed 26 KB. Pure raw Snappy frames over local SSH still reached
  only about 79–81% of bare SSH throughput in the framing control. More model training
  alone cannot eliminate that overhead.

## PTY is a separate experiment

The initial Linux experiment used independent Snappy blocks from 32 bytes up, requiring at
least 8 bytes net savings after a 4-byte escape header. Short literal output was sent
immediately. Eight of 14 Linux PTY workloads saved encrypted SSH bytes. Two binary workloads
grew about 0.3%. These thresholds and escape framing apply only to the PTY experiment.

On Windows 11, a native ConPTY sent 71 KiB bursts over OpenSSH. The S2 fast encoder tried
output reads of at least 256 B, kept the 8 B net savings rule and forwarded smaller writes
immediately. At a 10 Mbit/s output cap, median log completion fell from 75.1 to 32.6 ms.
Key-echo p95 during output fell from 61.8 to 21.7 ms. Random Base64 took 74.9 ms raw and
75.1 ms with S2. Four crossover rounds per condition verified the decoded PTY bytes.

Across 42 Linux captures, a 256 B cutoff tried 4,027 blocks and saved 2.03% of stream
bytes. At 1 KiB it tried 499 and saved 0.71%. Use 256 B as a starting point on output
already available. Keep input immediate. Shipping this experimental framing would require
peer negotiation on the PTY stream.

## Native validation and next run

The stock Linux OpenSSH/FUSE fixture passed nine scenarios, including compressed mixed
I/O, read-only enforcement, remote change notification, symlink escape rejection, busy
unmount and disconnect cleanup. Only the mixed I/O scenario explicitly enables compression.
Run the targeted baseline from the checkout:

```sh
tests/integration/ssh_docker.sh '^TestOpenSSH$/(^mount|^kill_validates_the_list|^SSH_disconnect_clears_forward_and_mount)'
```

The first sender hook compiled in a disposable checkout. The Windows transfer harness below
extends it to handle end-marked SFTP DATA, which can carry the payload inside the header.
It uses per-handle history for reads and writes and checks the reconstructed file bytes.
Native Windows client mounts require WinFsp.

## Windows 11 transfer results

A Linux FUSE client mounted an isolated directory on the real Windows 11 OpenSSH host.
The harness used the project SSH client, mount protocol and Windows SFTP handler.
Each round wrote and read four 2 MiB samples drawn from Dickens text, ZIP data, a Mozilla software
archive and alternating text/ZIP blocks. Policies ran in shuffled order with fresh mounts.
The confirmed timing runs disabled per-handle logging and used CPU inference on each sender.

Median application MiB/s, **upload / download**. Each rate is 8 MiB divided by the sum
of the four timed file operations in a direction. SSH setup and hashing were outside timing.

| Link and FUSE mode | Raw | Stock Snappy | Skip on content history | Adaptive MLP |
| --- | ---: | ---: | ---: | ---: |
| Uncapped, direct (5 rounds) | 8.40 / 8.91 | 9.58 / 10.14 | 9.69 / 10.26 | 9.23 / 10.23 |
| Uncapped, cached (5 rounds) | 8.17 / 11.07 | 9.50 / 11.07 | 9.55 / 10.97 | 9.57 / 11.10 |
| 20 Mbit/s, direct (3 rounds) | 2.34 / 2.34 | 2.86 / 2.84 | 2.86 / 2.85 | 2.87 / 2.85 |

- Text upload fell from 2,106,072 encrypted SSH bytes to 1,306,162 with stock Snappy
  (38.0% fewer, median of two runs).
- ZIP upload increased from 2,105,748 encrypted SSH bytes to 2,106,852 with stock Snappy.
- In a traced direct-I/O pass, both senders skipped 29 of 32 ZIP trials with the rule
  and 23 with the MLP. Neither skipped any text blocks. Skipping trials did not establish
  a repeatable throughput advantage across both link conditions.
- All 416 transfers in the final timing matrix passed SHA-256 checks. Windows hashed the
  208 uploaded files separately, and Linux checked every download. The encrypted byte
  comparison used 64 additional transfers and counts TCP payload, excluding TCP/IP headers.
- Directory listing, reads through a renamed open file, nonsequential read hashes and
  client read-only enforcement passed. A preliminary mount under Documents returned EBUSY
  during unmount. It was removed explicitly; final timed mounts used private temp paths.
- Use stock Snappy when choosing compression for this mixed workload. A single Windows
  host and four sequential samples do not establish a universal link-speed threshold.
  The cap paces SSH channel data in each direction; Windows disk caches were left warm.
  Windows was the file server. WinFsp client throughput remains unmeasured. The follow-up below measures sender CPU.

## Sender CPU and request latency on Windows transfers

Direct I/O, one outstanding 64 KiB application operation at a time. Each round uploaded and
downloaded 8 MiB each of ZIP data, Dickens text and alternating ZIP/text. The comparison
alternated run order across six uncapped pairs and four pairs at 20 Mbit/s. All 120 timed
file transfers passed SHA-256 checks outside timing. This workload differs from the preceding
whole-file test. Each cell shows **stock Snappy / skip rule**.

| Link | Direction | MiB/s | Sender CPU s/GiB | P50 ms | P95 ms | P99 ms |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| Uncapped | upload | 7.18 / 8.24 | 9.11 / 8.97 | 7.78 / 7.56 | 17.78 / 14.95 | 25.26 / 22.88 |
| Uncapped | download | 7.54 / 8.92 | 9.89 / 7.44 | 7.43 / 7.18 | 15.94 / 15.84 | 21.74 / 24.13 |
| 20 Mbit/s | upload | 2.90 / 2.86 | 13.62 / 13.93 | 23.66 / 24.04 | 28.25 / 28.55 | 30.02 / 31.94 |
| 20 Mbit/s | download | 2.87 / 2.84 | 11.50 / 11.83 | 25.45 / 25.52 | 27.21 / 28.20 | 41.42 / 47.35 |

Throughput uses the median per round including open and close. Latencies pool individual
read/write calls, excluding open and close. Sender CPU is summed user + kernel process time
per logical GiB. Upload measures the Linux FUSE client including SSH; download measures
the Windows file agent, excluding sshd. Windows CPU time had 15.625 ms granularity.

- Uncapped uploads used 1.5% less sender CPU. The rule was faster in 4/6 paired rounds.
- Uncapped downloads used 24.7% less sender CPU. The rule was faster in 3/6 paired rounds.
- Windows agent cycles/GiB on uncapped downloads changed by -8.9%.

A separate 1 GiB in-memory replay on each OS measured the encoder and framing paths with
network and disk excluded. Values below are median **CPU ms/GiB**, six runs per mode.
The control uses the candidate frame writer and always attempts compression.

| Host | Sample | Stock | Skip rule | Always-try control |
| --- | --- | ---: | ---: | ---: |
| linux | zip | 80 | 49 | 78 |
| linux | mixed | 1360 | 1324 | 1329 |
| linux | text | 2637 | 2581 | 2581 |
| windows | zip | 125 | 86 | 141 |
| windows | mixed | 1625 | 1609 | 1594 |
| windows | text | 3102 | 3258 | 3102 |

The rule saved encoder CPU on ZIP on both hosts. Mixed files gained little and text showed
no consistent saving. Keep stock Snappy as the general default in view of the capped results
and the variability between paired rounds.

Raw timings, paired differences, checksums, sources, build instructions and CPU replay
are in `~/Documents/mount-win11-cpu-bVx0ZURw/cpu-latency.zip`.

## CPU cost of enabling Snappy for copy and mount

On the same Windows SSH host, raw and standard Snappy each transferred the same ZIP,
text and mixed samples. Direct-I/O mount used one 64 KiB request at a time; copy used
its normal pipelined SFTP implementation and publication checks, with an experimental
Snappy adapter. Six paired rounds used the live link and four used a 20 Mbit/s channel
cap. Each command had an excluded warm-up pair. All 240 timed transfers passed SHA-256 checks.

Measured CPU seconds per logical GiB, summed across the Linux client, Windows agent and
the two sshd workers belonging to the test connection. Windows user + kernel times had
15.625 ms granularity. The shared sshd service and unrelated OS work are excluded.

| Transfer | Live raw → Snappy | Delta | 20 Mbit/s raw → Snappy | Delta |
| --- | ---: | ---: | ---: | ---: |
| cp upload | 10.19 → 9.79 | -0.40 | 25.69 → 24.30 | -1.39 |
| cp download | 11.41 → 13.39 | +1.98 | 21.90 → 28.49 | +6.59 |
| mount upload | 22.36 → 21.30 | -1.06 | 34.87 → 28.83 | -6.04 |
| mount download | 17.44 → 17.69 | +0.26 | 32.82 → 33.94 | +1.11 |

These are net process costs including SSH, framing and I/O. For a standalone codec
measurement, four paired 1 GiB memory replays compared raw copying with framed Snappy.
Median extra CPU seconds/GiB are shown as **encode / decode**.

| Payload | Linux | Windows |
| --- | ---: | ---: |
| zip | 0.075 / 0.054 | 0.086 / 0.109 |
| mixed | 1.346 / 0.607 | 1.516 / 0.781 |
| text | 2.737 / 1.203 | 3.133 / 1.438 |

For capped copy downloads, throughput grew from 2.37 to 2.91 MiB/s, while CPU cost rose
in all four pairs. For uncapped copy uploads, the Linux client spent 1.16 more CPU s/GiB
and the Windows SSH workers spent 1.56 fewer; the sign of the total varied across pairs.

The raw measurements, per-process splits, paired spread, source and reproduction notes
are in `~/Documents/snappy-cost-XGGGeAqM/snappy-cost.zip`.

## Local evidence

On the experiment machine, paths below are relative to `~/Documents/`. They are local
artifacts, not files fetched by the build. ZIP bundles contain sources, manifests, timing
results and reproduction notes; some corpus replays require matching system files.

| Evidence | Path |
| --- | --- |
| Windows transfer sources, samples, raw timings and hashes | `mount-win11-IuGVIykY/windows-transfer.zip` |
| Linux PTY captures, SSH replay and latency | `pty-compression-IONqlWEg/pty-experiment.zip` |
| Windows ConPTY key echo under load and S2 replay | `pty-large-laHp90Wi/experiment.zip` |
| Expanded mount corpus and per-file results | `mount-corpora-3HmwhvSk/mount-corpus-results.zip` |
| Rule, MLP, SSH throughput and framing control | `mount-context-tTMeVdP0/context-experiment.zip` |
| Byte-cost regression and weights | `mount-bytecost-esvFsPCM/mount-bytecost.zip` |
| Native baseline log, revision, candidate.patch, checkout pointer | `mount-native-92wh2p3d/` |

See [mount transport and cache contracts](mount.md) and [native test fixtures](build.md).
