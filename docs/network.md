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
| `mount HOST` | One SSH exec channel carries SFTP requests, replies and negotiated directory changes. | The data stream returns the mount version, account identity and remote home before starting SFTP. |
| `tun HOST[:tcp|udp]` | One SSH exec channel runs a network agent. TCP is the default; `:udp` selects UDP. | Windows captures selected protocols with WinDivert; Linux captures selected TCP or UDP flows with eBPF. |
| `mount ::` | The attached SSH session carries an approved SFTP export from the current remote directory to the client. | The client reviews the request and chooses the local mount directory. |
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
host keeps its own SSH carrier. Windows starts one UAC-elevated tunnel worker
on the first import. That worker owns the SSH carriers and shares one WinDivert
capture across imports; the account daemon remains unelevated and controls it
through a private named pipe. Linux attaches one eBPF capture to the user's
cgroup v2 slice and forwards matching TCP or UDP flows to the carrier selected by
destination IP.

The daemon resolves each SSH connection's IPv4 peer and captures traffic to
that exact address. Windows shares one WinDivert capture and Linux uses one
eBPF destination map, both across all imported peers. Neither platform creates
a TUN adapter, assigns virtual addresses, or adds routes.

Windows requests administrator permission when the first tunnel starts. The
elevated worker exits with the account daemon and is reused by later tunnel
tasks. UAC must elevate the current Windows account; alternate administrator
credentials cannot access that account's SSH key permissions. Linux needs
permission to attach eBPF hooks. Linux attaches TCP and UDP
hooks once. The small destination map has one entry per imported IPv4 address;
its bits select TCP, UDP, or both. Unregistered destinations pass through. UDP passes through by
default until `:udp` sets its bit.
The eBPF hook excludes the ssho daemon itself so its SSH control connections
cannot loop into the import. Both platforms also exempt the configured SSH
TCP port at each peer address.
A sudo-launched Linux daemon uses the invoking user's SSH config but has root
account state; use sudo for its later network task commands. A capability-delegated daemon
stays under the current account. Windows packages include the WinDivert runtime.
macOS network imports are unsupported.

`HOST_IP` is available in later local managed shells while the import is active.
`ssho kill ID` ends that host's forwarding. Windows tunnel shutdown closes that
host's SSH carrier; account-daemon shutdown closes the worker pipe and shared
WinDivert capture. Linux shutdown detaches the eBPF links.
`ssho kill --all --reset` clears local state. Before replacing an older release
with a running daemon, run this command with that release to cleanly stop its
registered imports. Tunnel targets must resolve to direct IPv4 SSH peers;
IPv6 peers and SSH proxy hops are unsupported.

A mount follows its [unmount rules](mount.md).
Windows uses the official WinDivert network layer driver to capture outbound
TCP and UDP packets for imported addresses. TCP is redirected to a local
listener and handled by the Windows TCP stack. UDP payloads travel over SSH
as datagrams, and WinDivert injects their replies on the originating interface.
The daemon package includes the signed driver, DLL, upstream license, and
README. The tunnel worker loads the driver after UAC elevation; the account
daemon and unrelated tasks remain unelevated.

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
streams over one existing carrier. Network imports use a 512 KiB flow-control window
per stream, 32 KiB frames, and a 4 MiB receive budget per smux session. The terminal task manager in
[`internal/tmux`](../internal/tmux/) owns terminal tasks and attachments.

`Datagram` preserves packet boundaries on a child stream using length framing.
On Windows, the carrier delivers UDP packets reliably and in order, so
retransmission can delay later packets. Linux's shared eBPF map enables UDP
capture separately for each `:udp` destination.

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
checks the request and uses the authorized route. An approved mount opens an
independent SSH connection along that route so the resource can outlive the
shell. Intermediate hosts relay the resource stream. The approved mount binds its
data handshake to the authorized request before starting SFTP on that carrier.
If the launch stream closes before startup commit, the daemon cancels
the resource launch. After commit, the daemon owns the resource even if
the initiating client loses the reply.
See the [SFTP extensions](sftp.md) for mount requests.

## Task and account commands

`pslist` reads the live task view from the local account daemon and
merges it with the saved observations of remote tasks. Each SSH inventory
replaces the saved snapshot for that destination. Live task updates run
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
