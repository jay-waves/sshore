# Network architecture

## Connection map

```text
Managed shell
  client ── loopback or SSH ── daemon ── inherited pipes / Yamux ── ssho-pty
                                 └── owns workspace and retained sessions

Native data paths                             Direct             Reverse
  ssho-mount   ◄── Mount RPC ──► ssho-export    local mount        peer mount
  ssho-capture ◄── Yamux ──────► ssho-forward   local capture      peer capture
```

Native workers carry traffic over SSH exec. The daemon owns registered tasks.
Windows uses UNC for WSL files and direct VSOCK for WSL tunnels.

## Shell channels

```text
Client                  sshd / dial                 Account daemon       PTY
  │── SSH exec ───────────►│ ssho dial --stdio            │                │
  │◄── version ────────────│                              │                │
  │── one JSON request ───►│── create or select task ─────►│── start/reuse ─►│
  │◄── endpoint + task ID ─│◄─────────────────────────────│                │
  │── direct-tcpip × 2 via sshd, attachment token ───────►│                │
  │◄────────── control + terminal data ──────────────────►│◄── Yamux ─────►│
```

| Path | Lifetime |
| --- | --- |
| [Managed shell](sessions.md) | Requires loopback forwarding. Retained tasks survive detach. |
| [PTY streams](../internal/pty/transport.go) | One pair per session on a shared workspace connection. |
| [PTY exit](../cmd/ssho-pty/session.go) | Input EOF allows output to drain. Control EOF cancels. |
| [Non-PTY command](../cmd/ssho/server_stdio.go) | Exec carries stdio and exit status. |
| [Plain fallback](../cmd/ssho/remote.go) | Interactive SSH terminal without detach or resume. |

The [Go TCP client](../internal/ssh/client.go) probes each SSH hop after 15 seconds,
then 15 seconds after each reply. A probe times out after 45 seconds. Traffic does
not reset the timer. WSL and native clients use separate transports.

## Worker ownership

| Operation | Owner → worker | Ready | Stop |
| --- | --- | --- | --- |
| Managed PTY | Workspace → ssho-pty | First PID | Close session control |
| Direct tunnel | CLI → capture | Validated IP | End child, return status |
| Reverse tunnel | Daemon → forward | Validated IP | Cancel child |
| Import | Daemon → mount | Volume and grant | Revoke grant |
| Reverse export | Daemon → export | Peer mount point | Close stdin |
| Incoming reverse mount | Dial handler → mount | Mount RPC | Close stop pipe |

```text
CLI                 Daemon                         Native worker
 │── launch ─────────►│ reserve task ID                  │
 │◄── credentials ───►│── spawn + secret on stdin ──────►│
 │                    │◄── prepared host and paths ─────│ first import only
 │                    │── reserve hostname, send mount ─►│
 │◄── ready ──────────│◄── validate address or path ────│
 │── commit ─────────►│ install stop handler and publish │
 │◄── started ────────│                                 │
                      │◄── exit, remove task ───────────│
```

Before commit, disconnect or rejection cancels startup. The [daemon](../cmd/ssho/daemon_tasks.go)
cannot publish a worker known to have exited. After readiness, the
[native SSH client](../common/ssh_client.cpp) handles reconnects. Never replay a launch
after a lost reply.

[Go](../internal/ssh/native_worker.go) supplies trusted host keys and one credential line.
Tunnels then close stdin. Mounts keep it for grant updates. Exporters read registration
and keep stdin open. Incoming mounts reserve stdio for binary RPC.

## Mounts

Compatible [imports](mount.md) share a volume and SSH connection. Each task grants one
directory. The last release closes stdin. Reverse exports expose one fixed root.
See [Mount RPC](mount-rpc.md) and [teardown](mount.md#change-notification-and-teardown).

## Tunnels

```text
Application → 127.9.x.y:port → capture ══ Yamux ══ forward → fixed IPv4:port
```

**Every port of the selected protocol is exposed.** Choose a trusted peer.
SSH tunnels require direct IPv4 peers. A reverse tunnel fixes the destination locally.

| Component | Constraint |
| --- | --- |
| [Event loop](../tunnel/tunnel_loop.hpp) | Capture and forward each run Yamux and local I/O on one Corosio executor. |
| [Setup](../tunnel/tunnel_start.hpp) | Both peers validate roles and protocols before traffic. |
| [Lease](../tunnel/tunnel_pool.hpp) | TCP and UDP can share an IP. Overlapping leases fail. |
| Reverse reconnect | Must recover the original virtual IP. |
| Capture | Windows uses WinDivert. Linux cgroup v2 hooks filter by real UID. |
| QUIC profile | Capture keeps 16 newest datagrams. Drop before send on missing credit or 10 ms expiry. |

### Tunnel task lifetime

Each [session](../tunnel/tunnel_loop.hpp) owns its Yamux multiplexer and a group of flows.
The transport pump and local service run together. Either can end the session. Each reports
its exit status as a value so a failed bind or handshake can win Capy's success-only race.

TCP connections, UDP associations and accepted Yamux streams join the group as they arrive.
A failed flow leaves its siblings running. Within a flow, the [relay](../tunnel/tunnel_relay.hpp)
joins its two pumps and half-close timer before returning.

On session exit, the two producers finish first. The loop shuts down Yamux, requests stop on
all remaining flows and waits for the last task frame to be destroyed. Only then can it release
the multiplexer, capture backend and virtual IP lease. The [capture side](../tunnel/tunnel_client_impl.hpp)
stores UDP associations in stable map nodes. Each association releases its route and erases
its node after its pumps and idle timer have exited.

The [lifetime tests](../tests/tunnel/relay.cpp) cover peer EOF, local failure, blocked I/O,
exhausted stream credit, failed launches and cleanup of coroutine arguments.

## WSL transport

```text
Windows ── WslLaunch ──► guest service
        ◄── private pipe with VM ID, port and one-use proofs
        ── Hyper-V socket ◄──► single-use VSOCK listener
                              ├── shell   SSH exec + IPv4 loopback forwarding
                              └── tunnel  Yamux directly to forwarder
```

Both sides verify the [launch proofs](../internal/wsl/wsl_windows.go).
Shells exchange [temporary ML-DSA-65 keys](../internal/ssh/wsl.go).
See [WSL integration](../BUILD.md#wsl-integration).
