# TODO

Optimize WSL stdio tunnel performance. Compare throughput, UDP packet rate, loss, p99 latency
and CPU cost against direct WSL NAT and port forwarding. Profile pipe I/O, buffer copies and
multiplexing under concurrent flows before changing batching or queue limits.

Parse selected SSH connection options directly in the CLI for SSH-capable commands.
Before implementation, review the SSH options and features and explicitly decide which
to support and which to reject. Pay particular attention to options that change PTY
allocation, session lifetime, or routing, and to conflicts with ssho options.

Directory synchronization (`pull` / `push`) remains a proposal. Revisit deletion
opt-in, conflict handling and optional watching before implementing it.

Explore a `pipe` command that exposes command I/O through a path for programs that
require one. Consider named pipes, streams, or character devices.

Run explicit `bash -c` in the command console on the host and in the directory
shown by the prompt.

Evaluate [eBPF for Windows](https://microsoft.github.io/ebpf-for-windows/) as a future
alternative to WinDivert for exact virtual IP capture. Verify TCP and UDP forwarding,
required privileges, and deployment on Windows 11 and Server 2025.

Validate Linux eBPF TCP and UDP forwarding, cleanup, and the installed
`CAP_BPF`/`CAP_NET_ADMIN` grants on Fedora with supported kernel versions.
Evaluate delegated BPF tokens for the user cgroup.

Restore Linux integration coverage in a musl environment. Keep the default OpenSSH/FUSE
fixture on Fedora and add musl as a separate compatibility job only when its loader and
native-library requirements can be tested without gcompat workarounds.

## Local VM Native Fast Path

- Evaluate VirtioFS for `mnt` across WSL, QEMU and Docker.
- Evaluate SSH over UDP/QUIC, including authentication, loss recovery and compatibility.
- Evaluate native tunnel transports: `AF_VSOCK` and `AF_HYPERV` (vsock).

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
