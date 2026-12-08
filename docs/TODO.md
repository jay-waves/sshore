# TODO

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

Give users a way to verify a pending local approval from a trusted local action.
A remote program can draw a fake approval prompt without requesting approval, so
the remote input lock never starts. Treat suspicious prompts as remote output and
check from a separate local terminal before proceeding.

Evaluate [eBPF for Windows](https://microsoft.github.io/ebpf-for-windows/) as a future
alternative to WinDivert for exact SSH peer IP capture. Verify TCP and UDP forwarding,
required privileges, and deployment on Windows 11 and Server 2025.

Validate Linux eBPF TCP and UDP forwarding, cleanup, and privilege requirements on
Fedora with the supported kernel versions.
Evaluate narrower Linux eBPF authorization than a root account daemon, including
`CAP_BPF`/`CAP_NET_ADMIN` and delegated BPF tokens for the user cgroup.

## Local VM Native Fast Path

- Evaluate VirtioFS for `mnt` across WSL, QEMU and Docker.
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
