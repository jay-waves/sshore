# Command network topology

## SSH commands

Installers set up the client on the current machine. On the first managed
connection, the client deploys its matching server through SSH and the standard
SFTP subsystem. For Unix hosts, `uname` identifies the target OS and CPU before
the client chooses a release and checks deployment permissions. Later
connections use the saved path and reopen SFTP only when checking a failed
launch. They publish a replacement if the binary is missing. Each client and
release has its own remote daemon and state.
The client shows HTTP download and SFTP upload progress on stderr when it
deploys a server from a release archive.

| Command | Transport | Startup exchange |
| --- | --- | --- |
| `shell`, `attach` | The initiating client owns the SSH connection. Each attachment uses separate SSH TCP channels for control and terminal data. | An exec channel selects or creates the remote task. The daemon validates the version and data-channel token in the attach request. |
| `shell HOST -- COMMAND` without a PTY | One SSH exec channel to the shell-command service. | The service runs the command through the account's shell and returns its exit status. |
| `import HOST` | One SSH exec channel carries SFTP requests, replies and negotiated directory changes. | The data stream returns the mount version, account identity and remote home before starting SFTP. |
| `import HOST://` | One SSH exec channel runs a network agent. A smux session carries control and one child stream per TCP connection or UDP association. | The account daemon assigns HOST_IP on its shared TUN subnet. The first packet to HOST_IP opens a remote loopback socket for its destination port. |
| `import ::` | The attached SSH session carries an approved SFTP export from the current remote directory to the client. | The client reviews the request and chooses the local import directory. |
| `lp HOST` | One SSH exec channel to the selected host. | The host returns its listener table in one reply. |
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

The daemon supervises mount and forward workers through their control pipes.
It owns one TUN adapter and userspace network stack for all local network imports.
Each imported host keeps its own SSH carrier. The stack selects the carrier by
destination IP and forwards TCP and UDP flows to the remote loopback port.

The first import configures the adapter at `172.30.0.1` and registers the connected
route for `172.30.0.0/24`. Later imports use that route. A conflicting IPv4 route
prevents setup. Set `SSHO_TUN_SUBNET` in the daemon's startup environment to use
another private IPv4 prefix. The first usable address belongs to the adapter.
The default subnet has 253 addresses for imported hosts.

The daemon needs network administration permission when opening and configuring
the adapter. Start it from an elevated terminal on Windows or with network
administration privileges on Linux. Adding or killing an import on an already
configured adapter only changes the daemon's mappings. Windows packages include
Wintun. macOS network imports are unsupported.

The daemon reserves each host's virtual address until reset, records it in
`~/.ssho/net/HOST/ip`, and sets HOST_IP in later local managed shells.
`ssho kill ID` ends that host's forwarding. Daemon shutdown removes the shared
adapter and route. `ssho kill --all --reset` also clears address reservations.
Before replacing an older release with a running daemon, run this command with
that release to cleanly close its registered per-host adapters.

A mount follows its [unmount rules](mount.md).
Linux attaches the kernel TUN file descriptor to gVisor's fd based endpoint.
Windows uses Wintun directly: inbound packets are copied once into gVisor and
released from the driver ring immediately; outbound packet views are copied
straight into the Wintun send ring without flattening an intermediate buffer.
The client uses Wintun as a packet device and does not use the WireGuard
tunneling protocol.

## Transparent compression

Remote mounts negotiate Snappy framing for SFTP by default. S2 encodes
independent blocks up to 64 KiB and sends incompressible blocks verbatim. Receivers check
each frame’s CRC.
Remote PTY output and `go` stdout compress only when the available bytes yield a net saving.
Prompts go out immediately. Stdin, separate stderr, approvals, ping and
forwarded TCP/UDP payloads travel uncompressed. See [measurements](benchmark.md).

## Transport boundaries

[`internal/ssh`](../internal/ssh/) owns the authenticated `Client` and its SSH
channels. A `Process` represents an exec channel and exposes input half-close,
output and exit status.
The daemon and mount protocols share bounded control framing before handing
the same byte stream to their application protocol.

File channels hand their streams to [SFTP](sftp.md) for paths, handles and file access.
The [mount worker](mount.md) serves the native filesystem and handles unmount.

[`StreamMux`](../internal/ssh/stream_mux.go) opens and accepts reliable child
streams over one existing carrier. Port forwards use a 512 KiB flow-control window
per stream, 32 KiB frames, and a 4 MiB receive budget per smux session. The terminal task manager in
[`internal/tmux`](../internal/tmux/) owns terminal tasks and attachments.

`Datagram` preserves packet boundaries on a child stream using length framing.
The carrier delivers packets reliably and in order. Retransmission can delay later
packets. UDP in a network import therefore runs over reliable SSH streams as well.
[UDP forwarding](../internal/tun/port/udp.go) owns local sockets, sender
routing, idle expiry and queue overflow. Small queued packets reuse storage after
successful sends. The framing buffer travels with the payload through the send.

The SSH packet reader also reads the identification line, preserving any
key-exchange bytes that arrived with it. Drained SSH channels reuse their last
receive queue element. Direct forward clients put child stream headers and
payloads into SSH packets from separate slices. Terminal output events own their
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
ciphers and integrity algorithms. `--ssh -v` and SSH `LogLevel DEBUG` enable the same output.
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

## Approved resources

When a remote shell requests access to the origin account, the origin daemon
checks the request and uses the authorized route. A mount or forward opens an
independent SSH connection along that route so the resource can outlive the
shell. Intermediate hosts relay the resource stream. The approved mount binds its
data handshake to the authorized request before starting SFTP on that carrier.
If the launch stream closes before startup commit, the daemon cancels
the resource launch. After commit, the daemon owns the resource even if
the initiating client loses the reply. Both forward paths preserve UDP
datagram boundaries and expire idle senders after one minute.
See the [SFTP extensions](sftp.md) for mount requests.

## Task and account commands

`list` reads the live task view from the local account daemon and
merge it with the saved observations of remote tasks. Live task updates run
in memory, so a slow or unavailable history database cannot delay publication.
Listing never starts a daemon or opens an SSH connection. If either source is
unavailable, listing shows the rows it could read and reports the failure.
`detach` updates the active task through its managing daemon. `kill ID` and `kill NAME`
resolve known tasks and send their full IDs to the managing daemon in one request.
`kill HOST --all` uses an
administrative SSH exchange to preview
and confirm shutdown. Add `--reset` to remove this client's current version
of the remote server and its data, or omit HOST to clear local state and caches.
`install` downloads the release over HTTPS. Before replacing the local
client, it uses the installed client to review its local daemon and, on a version
change, its recorded shell hosts. A changed SSH destination stops the upgrade
before it sends a shutdown request.

See [managed sessions](sessions.md), [approval](approval.md),
[mount implementation](mount.md) and [build and validation](build.md).

The built-in SSH client rejects executable configuration hooks, changed host
keys, `IdentityAgent`, and `PKCS11Provider`. The value `none` is accepted.
Any other setting, including a socket path or `SSH_AUTH_SOCK`, stops the
connection.
Background reconnects require existing host trust on every hop. Directory grants validate
each path component and perform file operations relative to the opened directory.
