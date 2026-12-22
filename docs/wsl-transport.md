# Native WSL 2 transport

Windows launches Linux workers with WslLaunch. The distribution must
provide wslinfo --vm-id. The VSOCK bootstrap requires no guest TCP listener.

```mermaid
flowchart LR
    P[ssho-pty] -->|SSH over Hyper-V Socket| S[ssho-shell]
    C[ssho-capture] -->|Yamux over Hyper-V Socket| F[ssho-forward]
    G[Windows SSH client] -->|inherited pipes| P
    S -->|exec ssho service| A[Guest service]
    A -->|create or attach| D[Guest Go daemon]
    S -->|direct-tcpip| D
    D --> T[PTY and cgroup v2]
    F --> L[Linux TCP or UDP service]
```

The [bootstrap](../common/vsock.cpp) uses the launcher's private stdout pipe. The worker
binds a dynamic AF_VSOCK port and publishes the VM GUID, port and two random one-use
proofs. Windows connects with AF_HYPERV. The guest accepts one host connection, closes
its listener and sends its proof first. Windows verifies it before sending the host proof.
A failed handshake ends the launch. There is no stdio fallback.

For [managed shells](../cmd/sshore/wsl_managed.go), [ssho-pty](../pty/native/main.cpp)
connects to [ssho-shell](../pty/native/server.cpp) with libssh. The peers exchange one-time
Ed25519 public keys over the authenticated socket. One worker executes `ssho service`.
Each loopback `direct-tcpip` stream uses a separate worker and SSH connection.
Other account operations still use the [Go bridge](../pty/legacy/ssh/worker.go).
Each daemon request requires its normal token.
The guest daemon registers the task, allocates its ID and owns the PTY in its delegated
scope. Closing the SSH connection leaves retained tasks with the daemon.

Standalone PTY workers use pinned key files and require their own delegated scope.
[Tunnel](../tunnel/capture_main.cpp) runs Yamux over the Windows
[IOCP stream](../common/windows/vsock_stream.hpp) and a Linux Corosio descriptor.

When the guest service is unavailable or incompatible, the CLI starts
[`ssho-pty --plain-wsl`](../pty/native/main.cpp) on the inherited console.
[WslLaunchInteractive](../common/windows/wsl.cpp) opens the default shell or runs the
quoted command in the current directory. This route has no managed session or VSOCK.

## Integration test

Set SSHO_TEST_WSL_DISTRO to the distribution name, SSHO_TEST_WINDOWS_CLIENT to the
Windows ssho.exe path and SSHO_TEST_WSL_BIN to the absolute Linux worker directory.
Run the [Go test](../tests/integration/vsock_windows_test.go) with the integration tag
and -run '^TestWSLVSock$'. It cross-compiles the Go echo helper for Linux and runs it
through the mounted Windows temp directory. The guest needs ssho on PATH, ssh-keygen and a systemd
user session. Only the separate WinDivert UDP test requires elevation.
