# TODO

Parse selected SSH connection options directly in the CLI for SSH-capable commands.
Before implementation, review the SSH options and features and explicitly decide which
to support and which to reject. Pay particular attention to options that change PTY
allocation, session lifetime, or routing, and to conflicts with ssho options.

Directory synchronization (`pull` / `push`) remains a proposal. Revisit deletion
opt-in, conflict handling and optional watching before implementing it.

Run explicit `bash -c` in the command console on the host and in the directory
shown by the prompt.

Give users a way to verify a pending local approval from a trusted local action.
A remote program can draw a fake approval prompt without requesting approval, so
the remote input lock never starts. Treat suspicious prompts as remote output and
check from a separate local terminal before proceeding.

Compare the old port-forward worker with `import HOST://` before removing the
worker. The old design maps selected local and remote ports over SSH streams and
supports reverse listeners and UDP. Network import assigns a virtual host IP;
connections to `HOST_IP:PORT` open remote loopback TCP or UDP sockets on demand.
It replaces local-to-remote service access, but does not provide reverse listeners.
Network import needs TUN permissions and Wintun on Windows; port forwarding does not.
Decide whether to remove the old internal worker after reviewing these differences.

Evaluate [eBPF for Windows](https://microsoft.github.io/ebpf-for-windows/) as a future
alternative to Wintun for network imports. Verify TCP and UDP forwarding for the
virtual address range, required privileges, and deployment on Windows 11 and Server 2025.

## Platform gaps

- Validate macOS hosted shell lifecycle, SSH deployment and mounts on Apple Silicon.
- Evaluate a macOS Network Extension packet tunnel for virtual network imports.
  Verify entitlement, signing, and deployment requirements.
- Add client and host builds for Intel macOS.
- Support handle-based canonical paths for Windows directory mounts.
- Allow a Windows hosted shell to act as the intermediate hop in a nested shell route.

## Out of scope

- Evaluating or implementing a macFUSE FSKit backend for macOS mounts.
- Split panes and tiled terminal layouts.
- Backward compatibility guarantees before v1.0.
