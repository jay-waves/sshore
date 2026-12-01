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

The best candidate tested used independent Snappy blocks from 32 bytes up, requiring at
least 8 bytes net savings after a 4-byte escape header. Short literal output was sent
immediately. Eight of 14 Linux PTY workloads saved encrypted SSH bytes; two binary workloads
grew about 0.3%. These thresholds and escape framing apply only to the PTY experiment.

## Native validation and next run

The stock Linux OpenSSH/FUSE fixture passed nine scenarios, including compressed mixed
I/O, read-only enforcement, remote change notification, symlink escape rejection, busy
unmount and disconnect cleanup. Only the mixed I/O scenario explicitly enables compression.
Run the targeted baseline from the checkout:

```sh
tests/integration/ssh_docker.sh '^TestOpenSSH$/(^mount|^kill_validates_the_list|^SSH_disconnect_clears_forward_and_mount)'
```

A disposable Linux checkout contains an **experimental sender hook** for per-handle reads
and writes. It compiled with `GOFLAGS=-buildvcs=false`; there is **no native candidate
test result** yet. Inspect the hook before reusing it: end-marked SFTP DATA may put the
payload in the header, bypassing a separate-payload hook. Confirm per-direction skip
counters, file-handle cleanup, seek reset and on-wire sizes on the actual path.

Next compare raw, stock Snappy and candidate on identical native mount workloads. Include
cached and direct I/O, remote hash verification after writes, open handles across rename,
directory snapshots, permissions and cleanup. Windows needs WinFsp on the **mounting
client**; using a Windows SSH server from Linux tests FUSE. Use a dedicated Windows account.
The native Windows candidate and ConPTY compression have not been validated.

## Local evidence

On the experiment machine, paths below are relative to `~/Documents/`. They are local
artifacts, not files fetched by the build. ZIP bundles contain sources, manifests, timing
results and reproduction notes; some corpus replays require matching system files.

| Evidence | Path |
| --- | --- |
| Linux PTY captures, SSH replay and latency | `pty-compression-IONqlWEg/pty-experiment.zip` |
| Expanded mount corpus and per-file results | `mount-corpora-3HmwhvSk/mount-corpus-results.zip` |
| Rule, MLP, SSH throughput and framing control | `mount-context-tTMeVdP0/context-experiment.zip` |
| Byte-cost regression and weights | `mount-bytecost-esvFsPCM/mount-bytecost.zip` |
| Native baseline log, revision, candidate.patch, checkout pointer | `mount-native-92wh2p3d/` |

See [mount transport and cache contracts](mount.md) and [native test fixtures](build.md).
