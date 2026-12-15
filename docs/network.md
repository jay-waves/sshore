# Command network topology

## SSH commands

Install `ssho` on the client and every SSH host. Remote commands run the
installed `ssho service` from the account's `PATH`; the client does not upload,
cache, or upgrade remote binaries. The top-level remote service and shell
handshakes require the same control protocol version before dispatch.
An interactive `shell` without `--no-login` or
`--no-profile` still opens a PTY when that service is missing or the protocol
does not match. The plain session has no task, so detach, mount, and tunnel
stay unavailable. `attach` and reconnect keep the protocol check.

On Windows, `WslLaunch` runs `ssho service wsl-agent` per managed WSL shell. The first
smux stream carries setup. Later streams connect to the selected account daemon endpoint.
`mount DISTRO` keeps its UNC shortcut.

`ssho tunnel DISTRO` returns a virtual IP for TCP on the distribution's `127.0.0.1`.
`WslLaunch` runs `ssho service` from the distribution's PATH and multiplexes flows over
stdio. The NAT IP in `user@ip` is for display only. Tunnels require no NAT or SSH server.
Pipe buffering and copying may increase latency or reduce throughput. Consider direct WSL
NAT access for services bound to that interface, or port forwarding with protocol support.

| Command | Transport | Startup exchange |
| --- | --- | --- |
| `shell`, `attach` | The initiating client owns the SSH connection. Each attachment uses separate SSH TCP channels for control and terminal data. | An exec channel selects or creates the remote task. The daemon validates the protocol version and data-channel token in the attach request. |
| `shell HOST -- COMMAND` without a PTY | One SSH exec channel carries stdin, stdout and stderr. | The service runs the command through the account's shell and returns its exit status. |
| `mount HOST` | One SSH exec channel carries SFTP requests, replies and negotiated directory changes. | The remote service checks protocol compatibility, then the mount handshake returns account identity and remote home. |
| `tunnel HOST[:IPv4][:PROTOCOL] [local]` | One SSH exec channel runs the remote tunnel agent. TCP is the default. See the profiles below. | The local tunnel worker captures selected protocols with WinDivert on Windows or selected flows with eBPF on Linux. |
| `tunnel local[:IPv4][:PROTOCOL] HOST` | The client exposes selected services on Linux `HOST`; remote traffic returns over SSH streams. The host worker uses the capabilities granted to the installed `ssho`. | Remote processes use the printed virtual IP and original port to reach the selected client-side address. The client daemon owns the task and SSH carrier. |
| `tunnel DISTRO[:IPv4][:PROTOCOL]` on Windows | WSL stdio | WinDivert routes the virtual IP to the distribution’s tunnel agent. |
| `mount local[:PATH] HOST` | The client exports the selected directory (defaulting to its home) over SFTP to `HOST`. | The remote mount appears at `~/n/<client-hostname>`. |
| `lsof HOST[:tcp|udp]` | One SSH exec channel to the selected host. | The host returns listeners for the selected protocol in one reply. |
| `ping` | The client measures connection setup and SSH protocol round trips. | Probes request a reply on the authenticated connection. |
| `copy-id` | An SSH exec operation against the selected account. | The command uses SSH authentication to install the selected public key. |

For `copy-id`, the client selects its installer from the authenticated SSH server banner.
Native Windows OpenSSH uses Windows PowerShell. Standard accounts use the profile's
`.ssh/authorized_keys`; the default administrator configuration uses the shared
`%ProgramData%/ssh/administrators_authorized_keys` and requires `--windows-admins`.
Custom sshd key-file locations require installation at the configured path.
The Windows installer streams the key list and rechecks its SHA-256 before appending.
Each phase has a 30-second deadline, and the line parser accepts lines below 64 KiB.

Each SSH control or terminal channel has its own flow-control window. Shell setup returns the
daemon endpoint and the selected shell's full task ID separately. Same-host switches reuse the
authenticated connection and open the new task ID at that endpoint. The terminal tree validates
the parent's reservation when the target attaches.
A connection started inside another shell uses that machine's client, SSH configuration and
credentials. The outer session stays attached throughout.

The daemon supervises mount workers through their control pipes. Each imported
host uses SSH or WSL stdio. Windows starts one UAC-elevated tunnel worker
on the first import; it owns the carriers and shares one WinDivert capture.
Linux starts one worker with `CAP_BPF` and `CAP_NET_ADMIN` on the first import;
it owns one eBPF capture and forwards matching flows to the carrier selected by
destination IP.
The account daemon remains unprivileged on both platforms and controls worker
lifecycle through a private pipe or socket.

Each capture worker allocates a virtual IPv4 address from `127.9.0.0/16` for each active
source and target IP. Use the last line printed by `ssho tunnel` or check `ssho pslist`.
The address can change after the last protocol stops. No route or TUN adapter is added.
Only registered address and protocol pairs are captured. Other loopback traffic passes through.

For example, `ssho tunnel work:192.168.1.10` and `ssho tunnel work:192.168.1.10:udp` share
an address. Another SSH host can expose the same private IP at a different virtual address.
The source side connects to the requested IPv4 address (default `127.0.0.1`) on the original
port. One task exposes all ports of its protocol on that address. Choose a trusted peer.
The IP is fixed at startup. A reverse peer cannot select a different client-side IP per flow.
The virtual pool, unspecified addresses, multicast, link-local and broadcast are excluded.

Windows requests administrator permission when the first tunnel starts. Linux
uses the capabilities granted to the installed `ssho`. Later tunnel tasks reuse
the shared worker.
Both workers close with the account daemon. UAC must elevate the current Windows
account; alternate administrator credentials cannot access that account's SSH
key permissions. Linux attaches TCP and UDP hooks once. The small destination
map has one entry per imported IPv4 address; its bits select TCP, UDP, or both.
Unregistered destinations pass through.

Profiles apply to every original port in either direction. The default is TCP.
`:udp` selects UDP. `:dns` reserves both TCP and UDP together for queries and TCP fallback.
`:quic` selects UDP with a short queue. Overlapping reservations are rejected.
No profile inspects payloads or restricts access to standard service ports.
The Windows worker reserves each active virtual IP across login sessions. Linux capture
is scoped to the user's cgroup. SSH connections to the real host remain independent.
The Linux worker uses the invoking user's SSH configuration and `~/.ssho`
state; the account daemon stays under the current user. Windows
packages include the WinDivert runtime. macOS tunnels are unsupported.

`HOST_IP` is available in later local managed shells while the import is active,
including WSL managed shells through `WSLENV`. Named IP imports use a suffix, for example
`WORK_192_168_1_10_IP`. Reverse mappings belong to the remote namespace and are not
injected into local shells.
`ssho kill ID` ends the selected protocol task. Windows tunnel shutdown closes that
host's SSH or WSL connection. Account-daemon shutdown closes the worker pipe and shared
WinDivert capture. Linux shutdown detaches the eBPF links.
`ssho kill --all --reset` clears account state. Stop the daemon and its tasks
before upgrading the installed program. SSH tunnels require direct IPv4 peers.
IPv6 peers and SSH proxy hops are unsupported.

A mount follows its [unmount rules](mount.md).
Windows uses the official WinDivert network layer driver to capture outbound
TCP and UDP packets for imported addresses. TCP is redirected to a local
listener and handled by the Windows TCP stack. UDP payloads travel over SSH or WSL stdio
as datagrams, and WinDivert injects their replies on the originating interface.
The [native forwarding loop](../native/divert.cpp) keeps TCP translations across filter
changes, rewrites packets and reinjects checked batches. Only UDP data and routing metadata
return to Go. On Linux, the [eBPF hooks](../native/bpf/tunless.bpf.c) store each UDP relay's
full socket cookie and destination together. The [native adapter](../native/ebpf.c) resolves
batches and rechecks the socket cookie and target before sending replies or releasing
a relay. Reconnecting a UDP socket to a new target starts a separate stream.
Both platforms combine concurrent replies without waiting to fill a batch.
The MSI includes the signed driver, shared native DLL, upstream license, and
README. The tunnel worker loads the driver after UAC elevation; the account
daemon and unrelated tasks remain unelevated.

## Transparent compression

Remote mounts negotiate Snappy framing for SFTP by default. The writer emits
independent blocks up to 64 KiB and sends a block uncompressed when Snappy
cannot reduce it by at least 12.5%. Receivers check each frame’s CRC.
Remote PTY output and `go` stdout compress only when the available bytes yield a net saving.
Prompts go out immediately. Stdin, separate stderr, ping and
forwarded TCP/UDP payloads travel uncompressed. See [measurements](benchmark.md).

## Transport boundaries

[`internal/ssh`](../internal/ssh/) owns the authenticated `Client` and its SSH
channels. A `Process` represents an exec channel and exposes input half-close,
output and exit status.
SSH service, daemon data and mount control messages use a four-byte big-endian
body length followed by that many JSON bytes. Readers check the length limit
before allocation and leave subsequent binary data on the same stream.

File channels hand their streams to [SFTP](sftp.md) for paths, handles and file access.
The [mount worker](mount.md) serves the native filesystem and handles unmount.

[`StreamMux`](../internal/ssh/stream_mux.go) shares a carrier across ordered streams.
Tunnels use 32 KiB frames, 2 MiB per stream and 32 MiB per session on demand.
Reverse mounts use 512 KiB and 4 MiB. [tmux](../internal/tmux/) manages terminal attachments.

`Datagram` uses length framing. UDP sends the target with the first packet and reads the
setup reply separately. TCP waits for setup. Full queues drop arrivals for that flow.
Ordinary UDP capture queues hold 128 packets. For `:quic`, capture and reply queues hold
16 packets and writers discard packets waiting over 10 ms. This excludes writes in flight,
kernel buffering and SSH retransmissions. SSH delivers data in order.
Linux reads up to 64 available IPv4 datagrams without waiting to fill a batch, checking each
loopback relay and socket cookie. See the [examples](../internal/tun/ebpf_linux/forward_linux_test.go).

The SSH packet reader also reads the identification line, preserving any
key-exchange bytes that arrived with it. Drained SSH channels reuse their last
receive queue element. Terminal output events own their
read buffers until the frontend consumes them. Run the loopback SSH benchmarks with:

```sh
go run ./scripts go test ./tests/benchmarks -run '^$' -bench '^BenchmarkSSH' -benchmem
```

The handshake benchmark reports reads through the end of the SSH identification
line. The channel benchmark measures allocations and latency for SSH echo traffic.

## SSH diagnostics

For SSH connections, `-v` sends diagnostics to stderr. These include the
resolved endpoint and user, server version and host key fingerprint, identity file paths
and public-key fingerprints, authentication results, and negotiated key exchange, host key,
ciphers and integrity algorithms. `-v` / `--verbose` and SSH `LogLevel DEBUG` enable
connection diagnostics.
For example, `ssho sh work -v` traces a shell connection.

On amd64, the default cipher order follows local AES-GCM hardware support. Explicit
`Ciphers` still sets the order. Host certificate checks cover the CA signature and RSA size.
Unset `RequiredRSASize` is 3072 bits. Ed25519 keys are unchanged. An RSA host
key or identity shorter than 3072 needs an explicit `RequiredRSASize`, which
can be as low as 1024 bits.
The client checks the opened private key and SSH config against the account's permissions.
With one explicitly configured, unencrypted software key, the client sends its signature in
the first public-key request. Key discovery, multiple identities, certificates and keys that
need a passphrase use the usual public-key offer first when the public key is available.

## Task and account commands

`pslist` reads the live task view from the local account daemon and
merges it with the saved observations of remote tasks. Each SSH inventory
replaces the saved snapshot for that destination. Live task updates run
in memory, so a slow or unavailable history database cannot delay publication.
Listing never starts a daemon or opens an SSH connection. If either source is
unavailable, listing shows the rows it could read and reports the failure.
`detach` updates the active task through its managing daemon. `kill ID...`
resolves known tasks and sends their full IDs to the managing daemon in one request.
`kill HOST --all` uses an administrative SSH exchange to preview and confirm
shutdown. Add `--reset` to clear the remote account's ssho state while keeping
the installed program. Omit HOST to clear local state.

See [managed sessions](sessions.md), [mount implementation](mount.md) and
[build and validation](build.md).

The built-in SSH client rejects executable configuration hooks, changed host
keys, `IdentityAgent`, and `PKCS11Provider`. The value `none` is accepted.
Any other setting, including a socket path or `SSH_AUTH_SOCK`, stops the
connection.
Background reconnects require existing host trust on every hop. Directory grants validate
each path component and perform file operations relative to the opened directory.
