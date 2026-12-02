# SFTP implementation

SSHore uses a [local copy of pkg/sftp v2](../sftp/) for managed file operations.
Its patches reduce sequential network round trips and let mounts reserve capacity for
interactive requests. Peers negotiate wire extensions during the SFTP v3 handshake.

## Paths

An empty local copy endpoint uses the current directory. An empty SSH endpoint uses the
remote home. The host's SFTP handler resolves relative names against its working directory.
On Windows, `C:\work` travels as `/C:/work` and `\\nas\share\work` as `/unc/nas/share/work`.
The explicit UNC prefix preserves the server and share when slash paths are cleaned.
An unqualified rooted copy path uses the working directory’s volume. See the
[host path resolver](../sftp/localfs/path.go) and [Windows mapping](../sftp/localfs/path_windows.go).

While browsing a remote directory, `lf` reuses recent SFTP listings for the preview and
for compacting single-child directories. When the cursor rests, one background reader checks
nearby directories. Moving the cursor cancels that work. The cache lasts only within the picker.
The browsing service supports directory listings and read-only archive handles for indexing.
On the local tab, opening a member extracts a temporary preview with a 128 MiB limit.
The browser removes these files when the archive view closes.
Pressing `q` prints the active tab's absolute directory path to stdout. Inside an archive,
this is the directory containing the archive. The path belongs to the selected machine.

## Copy I/O

When both operands are local or both name the same SSH host, the machine holding
the files runs the native copy. Linux and macOS use `cp -i` with closed stdin.
Windows uses PowerShell and `File.Copy` with overwrite disabled. A host-local SSH copy
uses the [program service](../cmd/sshore/program.go) and sends back the command's output
and exit status. An interrupted native copy can leave a partially written file.

An upload can use a path in a running writable SSH-backed mount as its destination,
for example `sshore cp report.txt ~/pi/src/`. The client reuses the mount's SSH route and
the receiver confines the copy to the mounted tree. An ordinary local destination
uses the local copy command.

Transfers between the client and a remote host stream through SFTP. Uploads pipeline writes
and append the SHA-256 digest to the data stream. A small download reads the expected size plus one byte
to detect growth. Larger downloads pipeline reads. Local files use ordinary OS caching. See the
[copy client](../internal/files/copyfs/client.go) and [Unix open flags](../internal/files/copyfs/source_unix.go).

Copy and mount share a 64 KiB data limit per SFTP request. The packet reader bounds
directory replies before decoding. Uploads stage the data and verify SHA-256 before
publication and preserve an existing destination. Copy runs in the foreground and reports byte progress on stderr, including
bytes read from stdin. A shell with job control can background a non-interactive copy with
`&`. See [transfer limits](../internal/files/sftp.go) and the [copy server](../internal/files/copyfs/server.go).

Recursive transfers put a named source directory under the destination directory, creating
the destination if needed. Use `src/` or `src/.` to copy its contents directly.
New files retain the source modification time to whole seconds. After an interrupted transfer,
the receiver discards the unfinished file. Repeating the command skips files with matching
sizes and modification times without reading their contents.
With `--checksum`, equal sizes trigger SHA-256 comparison at each endpoint regardless of time.
Conflicting files are preserved and reported after other files finish.
Sibling files share one connection for concurrent metadata checks and small transfers.
Each check names its destination, so even a large destination directory needs no listing.
Large files use the data pipeline one at a time.
See the [recursive copy timings](benchmark.md#recursive-copy-over-a-high-latency-link).

## Metadata in one round trip

- A download opens its source and obtains attributes from the same handle in one reply.
  Without the extension, the client sends `OPEN` followed by `FSTAT`. [OpenWithStat](../sftp/open_stat.go)
- Mount startup obtains the canonical root and its attributes together. Other servers receive
  `REALPATH` followed by `STAT`. [RealPathWithStat](../sftp/realpath_stat.go)

## End markers

Copy and mount peers opt in to end markers during the SFTP v3 handshake. The agent can
attach EOF to the last block of file data and EOL to the last batch of directory
entries. Each marker saves a request to confirm the end. File EOF applies to that
read only, so a later read on the same handle can see appended data. Unnegotiated
sessions use ordinary v3 replies.

The extension follows the optional fields in the SFTP v6 draft's
[data response §9.3](https://datatracker.ietf.org/doc/html/draft-ietf-secsh-filexfer-13#section-9.3)
and [name response §9.4](https://datatracker.ietf.org/doc/html/draft-ietf-secsh-filexfer-13#section-9.4).

## Directory watches

When both peers offer `directory-watch@jay-waves.github.io` version 1, a mount can subscribe
to a directory and optionally drop a previous subscription in the same extended request.
The server replies with ordinary SFTP status. After a change, it sends a private type-210
packet with a zero ID and one path string. An empty path invalidates all cached metadata.
Events share the file stream’s framing and compression. They do not complete requests or
occupy a request slot while the directory is idle. See the [extension](../sftp/directory_watch.go)
and [mount cache behavior](mount.md#change-notification-and-teardown).

## Request scheduling

The library lets a client admit requests before they take a reply slot or the send lock.
The mount uses this hook to reserve slots for metadata and small reads while bulk I/O is
in flight. See the [admission hook](../sftp/request_admission.go) and
[mount scheduling policy and benchmarks](mount.md#request-scheduling-during-bulk-transfers).
