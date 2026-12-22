# Native WSL 2 transport

Windows launches one Linux worker per session with WslLaunch. The distribution must
provide wslinfo --vm-id. No guest TCP port or persistent listener is required.

```mermaid
flowchart LR
    P[ssho-pty] -->|SSH over Hyper-V Socket| S[ssho-shell]
    C[ssho-capture] -->|Yamux over Hyper-V Socket| F[ssho-forward]
    S --> T[PTY and cgroup v2]
    F --> L[Linux TCP or UDP service]
```

The [bootstrap](../common/vsock.cpp) uses the launcher's private stdout pipe. The worker
binds a dynamic AF_VSOCK port and publishes the VM GUID, port and two random one-use
proofs. Windows connects with AF_HYPERV. The guest accepts one host connection, closes
its listener and sends its proof first. Windows verifies it before sending the host proof.
A failed handshake ends the launch. There is no stdio fallback.

[PTY](../pty/native/routes.cpp) passes the connected socket to libssh. It still checks
the pinned host key and client identity. The managed Linux shell needs cgroup v2 delegation.
Direct WslLaunch does not inherit the guest daemon's scope. Until guest daemon handoff
is wired, supply a delegated launcher with --worker as in the integration test.
[Tunnel](../tunnel/capture_main.cpp) runs Yamux over the Windows
[IOCP stream](../common/windows/vsock_stream.hpp) and a Linux Corosio descriptor.

When the guest service is unavailable or incompatible, the CLI starts
[`ssho-pty --plain-wsl`](../pty/native/main.cpp) on the inherited console.
[WslLaunchInteractive](../common/windows/wsl.cpp) opens the default shell or runs the
quoted command in the current directory. This route has no managed session or VSOCK.

The [Go agent transport](../internal/wsl/transport.go) still starts the guest daemon
service over pipes. Non-interactive commands, UNC home expansion and status queries
share its [WslLaunch adapter](../internal/wsl/api_windows.go).

## Integration test

Set SSHO_TEST_WSL_DISTRO to the distribution name, SSHO_TEST_WINDOWS_CLIENT to the
Windows ssho.exe path and SSHO_TEST_WSL_BIN to the absolute Linux worker directory.
Run the [Go test](../tests/integration/vsock_windows_test.go) with the integration tag
and -run '^TestWSLVSock$'. It cross-compiles the Go echo helper for Linux and runs it
through the mounted Windows temp directory. The guest needs ssh-keygen and a systemd
user session. Only the separate WinDivert UDP test requires elevation.
