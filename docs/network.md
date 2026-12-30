# Network architecture

For a managed shell, follow two connections. The client reaches the account daemon on
the selected host. That daemon connects to a PTY worker on the same machine. Each
connection has its own lifetime, so a retained session can survive a client disconnect.

## Connection map

| Path | Carrier | Protocol | Endpoints |
| --- | --- | --- | --- |
| Local attachment | Loopback TCP | Daemon control and terminal data | Go client ↔ Go daemon |
| Remote shell | TCP | SSH | Go client ↔ sshd |
| WSL shell | VSOCK | SSH | Go client ↔ Go guest service |
| Daemon to PTY | Inherited pipes | Yamux | Go daemon ↔ Go `ssho-pty` |
| Remote mount | SSH exec over TCP | Mount RPC | C++ `ssho-mount` ↔ `ssho-export` |
| Remote tunnel | SSH exec over TCP | Yamux | C++ `ssho-capture` ↔ `ssho-forward` |
| WSL tunnel | VSOCK | Yamux | C++ `ssho-capture` ↔ `ssho-forward` |

The last three rows show the workers carrying traffic. Go handles command setup and
task registration. A Windows mount of a WSL distribution uses its UNC path.

For native SSH connections, [Go](../internal/ssh/native_worker.go) resolves the destination,
selects trusted host keys and prepares the worker arguments. The first stdin line carries
the password or encoded identities. Mount workers keep stdin open for control messages.
The [native client](../common/ssh_client.cpp) owns the connection and reconnects after
readiness without another credential exchange with Go.

## Shell channels

The Go TCP client probes each authenticated hop 15 seconds after login or the last probe
reply. A positive or negative SSH reply confirms liveness. After 45 seconds without a reply,
the client closes the connection. Probes continue during transfers because the SSH library
does not expose authenticated packet activity. Local pipes, WSL VSOCK and native wolfSSH
workers do not use this timer.

An SSH **channel** is an independently flow-controlled stream within an authenticated
connection. The [Go client](../cmd/ssho/ssh_connection.go) uses two channel types.

1. **Exec starts an operation.** The client requests the fixed command `ssho dial --stdio`.
   After a version greeting it sends one bounded JSON request. The [dispatcher](../cmd/ssho/server_stdio.go)
   reads the operation and its arguments from the stream. For a command without a PTY,
   this channel carries standard input, output, errors and exit status.
2. **Direct TCP connects to a managed task.** Shell setup returns a daemon endpoint and
   task ID. The client opens separate `direct-tcpip` channels for control and terminal data.
   The daemon checks the attachment token. The SSH server must permit loopback forwarding.

[Daemon RPC](../cmd/ssho/daemon.go) handles shell creation, task selection, console
queries, detach requests and route confirmation. Remote calls use the existing SSH connection
to reach the daemon control endpoint. The attachment stream keeps ordered input barriers,
resize events, handoff offers and exit notifications together. Protocol 8 requires matching
clients and daemons. Stop an older daemon with its own executable before upgrading.

A same-host switch reuses the authenticated connection. Starting a new SSH client inside
a shell uses that machine's configuration and credentials. See [session ownership](sessions.md).

The daemon starts a [local PTY worker](../cmd/ssho-pty/local.go) with private inherited pipes.
Sessions in one workspace share a [Yamux connection](../internal/pty/transport.go).
Each session gets one stream for terminal bytes and one for control messages. Closing the input
side leaves output readable. Closing the control stream cancels that session. The daemon owns
retention and releases the worker when the workspace shuts down. If the connection dies,
the next session starts a new worker. The session API handles input, resizing, signals
and process queries. Concurrent queries share one request until its reply arrives.

Local pipes carry plaintext and require no SSH keys. The worker's explicit `--stdio-ssh` and
`--vsock` transports still authenticate SSH peers. The [SSH](../cmd/ssho-pty/ssh.go) and
[Yamux](../cmd/ssho-pty/local.go) adapters translate protocol messages for the same
[session handler](../cmd/ssho-pty/session.go), which owns launch, I/O, control and exit.

The Go client owns [authentication](compatibility.md#ssh-compatibility), `copy-id` and
[explicit ping](../cmd/ssho/ssh_ping.go). It sends no periodic SSH probes.
Daemon heartbeats track task ownership separately.

## WSL transport

Windows uses `WslLaunch` to start a guest service. The [private launch pipe](../internal/wsl/wsl_windows.go)
delivers the VM ID, a dynamic port and one-use proofs. Windows connects through a Hyper-V
socket to the guest's VSOCK listener. The listener accepts one connection and closes.
Each side verifies the other before proceeding. No guest TCP listener is needed for login.

- **Shell.** The client and guest [exchange temporary ML-DSA-65 public keys](../internal/ssh/wsl.go).
  The [guest](../internal/sshfront/guest_linux.go) and [PTY worker](../cmd/ssho-pty/main.go) share
  [SSH server authentication](../internal/ssh/server.go). The guest handles the SSH exec
  request in process and limits forwarding to IPv4 loopback. The worker accepts only sessions.
- **Tunnel.** The capture worker runs Yamux directly over VSOCK to the guest forwarder.
  This path requires no SSH server.

See [WSL integration checks](../BUILD.md#wsl-integration).

## Plain shell fallback

When the remote service is unavailable, an eligible interactive shell can
[open a plain terminal](../cmd/ssho/remote.go) on the authenticated SSH connection.
There is no remote managed task to detach or resume.

## Mounts

Compatible imports share a local `ssho-mount` and a remote `ssho-export` over one SSH session.
The [shared root](mount.md) exposes only the union of the active directory grants.
A reverse export starts the exporter locally. For a managed export, the remote
`ssho dial --stdio` registers the task before handing the stream to the mount worker.
See [Mount RPC](mount-rpc.md) and [mount teardown](mount.md#change-notification-and-teardown).

## Tunnels

A tunnel gives a fixed IPv4 destination a virtual loopback address in `127.9.0.0/16`.
Connecting to port 3000 on that address reaches port 3000 on the destination.
**Every port** of the selected protocol is exposed. Choose a trusted peer.

- **Forward.** Capture runs locally and the peer runs `ssho-forward`.
- **Reverse.** The peer runs `ssho-capture` and the client fixes the local destination.
  The peer cannot choose a different destination for each flow.

The capture worker uses WinDivert on Windows or eBPF on Linux.
Linux attaches to the cgroup v2 root. TCP connect and UDP connect/send hooks check the
calling task's real UID against the capture process's local UID. Reply handling uses
socket cookies. This covers sessions outside systemd user slices.
It intercepts only reserved address and protocol pairs. SSH tunnels require direct IPv4
peers. The [setup exchange](../tunnel/tunnel_start.hpp) checks roles and protocol choices
before traffic starts. Yamux multiplexes individual flows over the connection.
Each receiver batches window updates until it consumes 4 KiB, or returns credit sooner
when the remaining window cannot fit a maximum-sized datagram and its length prefix.

Mount and tunnel share [SSH setup](../common/ssh_client.cpp), the
[channel stream](../common/ssh_channel_stream.hpp) and the [stdio adapter](../common/stdio_stream.hpp).
The capture executor drives TCP accepts and packet batches. Linux waits on the UDP socket
before `recvmmsg`. Windows waits for overlapped WinDivert receives. Each UDP flow has a
bounded backlog so a flow waiting for Yamux credit does not stall unrelated flows.
The QUIC profile keeps the newest 16 datagrams in the capture queue. In either direction
it drops a whole datagram if credit is unavailable or its 10 ms queue deadline has passed
before transmission starts. Data already sent over SSH remains subject to TCP retransmission.
See the [tunnel benchmark](benchmark.md#native-ssh-tunnel).

For a reverse tunnel the [local daemon](../cmd/ssho/daemon_tasks.go) registers the task
and [starts the forwarder](../cmd/ssho/tun.go). The forwarder runs the remote capture worker
through SSH exec. The capture worker confirms setup after opening the listener and capture
backend. The forwarder then reports the allocated address to the daemon. Stopping the task
cancels the local forwarder and closes its SSH connection. The remote worker owns its
leases for the lifetime of that process.

A **lease** reserves a protocol on a virtual address. TCP and UDP for the same destination
can share an address. Overlapping reservations fail. A reverse reconnect requests the
original address and fails if it changes. After the last lease ends, the
[address pool](../tunnel/tunnel_pool.hpp) can reassign the address.

Later local managed shells receive `HOST_IP` for an active import, or a name such as
`WORK_192_168_1_10_IP` for a specific target. Reverse mappings belong to the remote host.
