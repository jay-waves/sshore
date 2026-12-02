# Command network topology

## SSH commands

Installers set up the client on the current machine. On the first managed
connection, the client deploys its matching server through SSH and the standard
SFTP subsystem. Later connections use the saved path and only reopen SFTP
when checking a failed launch. They publish a replacement if the binary is
missing. Each client and release has its own remote daemon and state.
The client shows HTTP download and SFTP upload progress on stderr when it
deploys a server from a release archive.

| Command | Transport | Startup exchange |
| --- | --- | --- |
| `shell`, `start`, `attach` | The initiating client owns the SSH connection. Each attachment uses separate SSH TCP channels for control and terminal data. | An exec channel selects or creates the remote task. The daemon validates the version and data-channel token in the attach request. |
| `go HOST -- PROGRAM` with standard streams | One SSH exec channel to the program service. | The service runs the program with the supplied arguments and returns its exit status. |
| `copy` | One SSH exec channel carries SFTP for the entire batch. | The service returns the version and remote home, then SFTP negotiates its protocol. |
| `mount` | One SSH exec channel carries a `StreamMux` with SFTP and optional notification streams. | The data stream returns the mount version, account identity and remote home before starting SFTP. |
| `forward` | One SSH exec channel per connection attempt. A smux session carries one control stream and one stream per TCP connection or UDP sender. | The service reports readiness after opening the required remote listener. Reconnect attempts establish a new SSH connection. |
| `ping` | The client measures connection setup and SSH protocol round trips. | Probes request a reply on the authenticated connection. |
| `copy-id` | An SSH exec operation against the selected account. | The command uses SSH authentication to install the selected public key. |

For `copy-id`, the client selects its installer from the authenticated SSH server banner.
Native Windows OpenSSH uses Windows PowerShell. Standard accounts use the profile's
`.ssh/authorized_keys`; the default administrator configuration uses the shared
`%ProgramData%/ssh/administrators_authorized_keys` and requires `--windows-admins`.
Custom sshd key-file locations require installation at the configured path.
The Windows installer streams the key list and rechecks its SHA-256 before appending.
Each phase has a 30-second deadline, and the line parser accepts lines below 64 KiB.

Each SSH control or terminal channel has its own flow-control window. Same-host switches reuse
the authenticated SSH connection and open the same daemon endpoint by full task ID as ordinary
attachments. The terminal tree validates the parent's reservation when the target attaches.
A connection started inside another shell uses that machine's client, SSH configuration and
credentials. The outer session stays attached throughout.

The daemon owns each registered mount or forward worker through its control pipe. Closing the
pipe or sending SIGTERM to the worker requests shutdown. A forward cancels its current connection
attempt, active session, or retry delay. A mount follows its [unmount rules](mount.md).

## Transport boundaries

[`internal/ssh`](../internal/ssh/) owns the authenticated `Client` and its SSH
channels. A `Process` represents an exec channel and exposes input half-close,
output and exit status.
The daemon and mount protocols share bounded control framing before handing
the same byte stream to their application protocol.

Remote copies, file browsing, and mounts negotiate standard Snappy framing for SFTP by default.
S2 handles independent blocks up to 64 KiB. Receivers check the frame CRC, and copy keeps its
SHA-256 verification before publication. File notifications use their own stream.
Remote PTY output and program stdout encode only immediately available blocks with a net saving.
Stdin, separate stderr, approvals, ping, and TCP/UDP tunnel payloads keep their original bytes.
Use `--no-compress` on a file or terminal command to request verbatim transfer.
PTY output can contain echoed input. Use the same flag when output length is sensitive.
See the [measurements and tradeoffs](transport-results.md).

[The copy client](../internal/files/copyfs/client.go) and
[server](../internal/files/copyfs/server.go) own approved endpoints, exact-size transfers, digest verification and no-overwrite publication.
The [SFTP library](../sftp/) owns requests, file handles and negotiated extensions.
Its [packet stream](../sftp/packetstream/) tracks in-flight requests and limits directory
replies before decoding. Copy and mount select the [same limits](../internal/files/sftp.go).
[localfs](../sftp/localfs/) translates remote host paths, including Windows drives and UNC shares,
for direct copy, mount operations and directory watches.

The [mount backend](../internal/files/mountfs/backend.go) owns the selected root, snapshots, cache and
invalidation. The [scheduler](../internal/files/mountfs/scheduler.go) reserves capacity for browsing.
[FUSE](../internal/files/mountfs/fuse_unix.go) and [WinFsp](../internal/files/mountfs/winfsp_windows.go)
translate native callbacks, errors and attributes. The worker owns cancellation and unmount.

[`StreamMux`](../internal/ssh/stream_mux.go) opens and accepts reliable child
streams over one existing carrier. Forwarding and mounts use a 512 KiB flow-control window
per stream, 32 KiB frames, and a 4 MiB receive budget per smux session. The terminal task manager in
[`internal/tmux`](../internal/tmux/) owns terminal tasks and attachments.

`Datagram` preserves packet boundaries on a child stream using length framing.
The carrier delivers packets reliably and in order. Retransmission can delay later
packets. [UDP forwarding](../internal/ports/udp.go) owns local sockets, sender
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

## Diagnostics and browsing

For SSH connections, `-v` and `--verbose` send diagnostics to stderr. These include the
resolved endpoint and user, server version and host key fingerprint, identity file paths
and public-key fingerprints, authentication results, and negotiated key exchange, host key,
ciphers and integrity algorithms. `--ssh -v` and SSH `LogLevel DEBUG` enable the same output.
For example, `sshore sh work -v` traces a shell connection.

On amd64, the default cipher order follows local AES-GCM hardware support. Explicit
`Ciphers` still sets the order. Host certificate checks cover the CA signature and RSA size.
The client checks the opened private key and SSH config against the account's permissions.
With one explicitly configured, unencrypted software key, the client sends its signature in
the first public-key request. Key discovery, multiple identities, certificates and keys that
need a passphrase use the usual public-key offer first when the public key is available.

Copy runs in the foreground. In a shell with job control, append `&` to run a
non-interactive copy in the background. Use explicit paths and SSH credentials
that require no prompt.

Direct copies use the current directory for an empty local path and the remote home for an
empty SSH path. Copy transfers show byte progress on stderr. Stdin uploads show the bytes read
so far. Use `sshore lf` for the three-column browser.
The header identifies the host and directory being browsed. Use `gg` and `G`
to jump to the top or bottom of the current list. Use `/` or `?` to search
filenames forward or backward. Use `n` to repeat in the same direction and
`N` to repeat in reverse. In a directory picker, Enter
chooses the highlighted directory and `./` chooses the directory being browsed.
Use `l` or the right arrow to enter a highlighted directory.
In a local picker that owns the terminal, `e` opens the highlighted file with
`EDITOR` and `i` opens it with `PAGER`. Both sample the start of the file and
skip likely binary files. Missing settings are shown in the picker.
The browser reads directories on demand and caches recent listings. The shell
console's `lf` requests the same pair over its existing control channel.

The file browser opens the remote home directory when given an SSH host. Tab switches
machines while preserving each directory and cursor. Space toggles a mark and moves down. Esc clears
the marks. Press `p` to paste marked items into the current directory. In `sshore lp HOST`, mark ports with Space and switch machines with Tab.
Press `f` on the destination to forward the marked ports. Esc clears the selection. Use `u` for UDP and `t` for TCP.
The header shows whether the account on the selected host has administrator privileges.
In standalone `sshore lf`, press `:` for the command line. `:pwd` displays the current directory
path. Press `y` to copy it. `:mkdir My Folder` creates a directory on the active endpoint. Press `r` to refresh the listing.
Tab completes names from the active directory in `mv` and `mkdir`. Quote names
containing spaces in `mv`, for example `:mv "old note" "new note"`. Quotes are optional in
`mkdir`. Esc cancels the command.
Ctrl+C exits the browser.
For local paths, `o` uses the system default app. Use
`l` to enter a directory or open a file, `e` for the editor and `i` for the pager.
In the port browser, press `y` to copy the selected address through the terminal's
OSC 52 clipboard support. Both browsers use `j` / `k` and the arrow keys to move.
File searches, file commands and port filters share Readline editing. Left and Right move the
cursor, and Ctrl+A / Ctrl+E jump to the start or end of the line.
In the port browser, `/` previews a filter as you type. Enter applies it, Esc restores the
previous filter and cursor, and Ctrl+U erases the input. The applied filter stays visible.
Outside the input, Esc clears marks first, then the active machine’s filter.
`r` refreshes the list and `s` switches between port and process sorting.
In standalone `sshore lf`, press `l` or Right to enter a ZIP, TAR, tar.gz/tgz or gzip
file on either endpoint. Left at its root returns to the enclosing directory. Use
`o` to open a temporary copy, or mark a file and paste it outside the archive.
Temporary previews last while browsing that archive. The 128 MiB preview limit
applies to decompressed content. For larger members of a local ZIP, `o` opens the ZIP
in the system app. Copies can exceed the limit. Compressed TAR needs a sequential scan.
The directory index accepts up to 250,000 files and directories, including the root.
See the command help for endpoint syntax.

## Approved resources

When a remote shell requests access to the origin account, the origin daemon
checks the request and uses the authorized route. A mount or forward opens an
independent SSH connection along that route so the resource can outlive the
shell. Intermediate hosts relay the resource stream. The approved mount binds its
data handshake to the authorized request, then opens its notification stream on
the same carrier.
If the launch stream closes before startup commit, the daemon cancels
the resource launch. After commit, the daemon owns the resource even if
the initiating client loses the reply. Both forward paths preserve UDP
datagram boundaries and expire idle senders after one minute.
An approved copy uses an authorized file stream for SFTP. For downloads, copy servers advertise
`open-stat@jay-waves.github.io` so a client can open its source and check the attributes of that
handle in one round trip. Other servers receive the usual `OPEN` and `FSTAT` requests.

## Task and account commands

`list` and `pstree` read the live task view from the local account daemon and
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
before it sends a shutdown request. Copies do not add hosts to the review.

See [managed sessions](sessions.md), [approval](approval.md),
[mount implementation](mount.md) and [build and validation](build.md).

The built-in SSH client rejects executable configuration hooks and changed host keys.
Background reconnects require existing host trust on every hop. Directory grants validate
each path component and perform file operations relative to the opened directory.
