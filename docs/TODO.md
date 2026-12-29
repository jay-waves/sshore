# TODO

Explore a `pipe` command that exposes command I/O through a path for programs that
require one. Consider named pipes, streams, or character devices.

**RDMA??**

Measure WSL VSOCK tunnel UDP packet rate, loss and p99 latency.

WSL Consomme/ Network Mode (用户态 Socket 转发), VPN compatibility.

- Evaluate replacing daemon arpc control RPC with the standard library's net/rpc
  over gob; account for method wrappers, cancellation semantics, and protocol
  version compatibility.

Run explicit `bash -c` in the command console on the host and in the directory
shown by the prompt.

Evaluate [eBPF for Windows](https://microsoft.github.io/ebpf-for-windows/) as a future
alternative to WinDivert for exact virtual IP capture. Verify TCP and UDP forwarding,
required privileges, and deployment on Windows 11 and Server 2025.

Linux version in a musl environment (C/C++ compatibility, native loader and lib). 

## Windows transport performance

- Trace TCP sends and scheduler waits with ETW alongside [Tracy](profiling.md).
  Compare [bulk transfers](benchmark.md#native-ssh-tunnel) with and without the
  `-64k` suffix on loopback and across two hosts. Splitting the benchmark sender's
  1 MiB write reduced long waits on loopback. The production relay already uses
  64 KiB buffers. Check which delays persist on a real link before changing IOCP.
- Profile both ends of `solo-stat` to separate exporter work from pipe and thread
  wake-up latency. Verify any improvement with WinFsp.
- Investigate the intermittent Windows test discovery exit `0xc0000374` with
  `SSHO_TRACY=ON`. It occurred once and did not recur in 40 test listings.

## Local VM Native Fast Path

- Evaluate VirtioFS for `mnt` across WSL, QEMU and Docker.
- Evaluate SSH over UDP/QUIC, including authentication, loss recovery and compatibility.

## Platform gaps

- Add a native macOS installer. It should handle the Network Extension if adopted.
- Validate macOS hosted shell lifecycle and mounts on Apple Silicon with ssho
  preinstalled on the SSH host.
- Evaluate a macOS Network Extension transparent proxy for virtual network imports.
  Verify entitlement, signing, and deployment requirements.
- Add client and host builds for Intel macOS.
- Support handle-based canonical paths for Windows directory mounts.
- Allow a Windows hosted shell to act as the intermediate hop in a nested shell route.

## Out of scope

- Evaluating or implementing a macFUSE FSKit backend for macOS mounts.
- Split panes and tiled terminal layouts.
- Backward compatibility guarantees before v1.0.
