# SFTP mount transport

The legacy Go worker uses patched [pkg/sftp v2](../scripts/patches/sftp.patch) for remote filesystem mounts.
Peers negotiate protocol extensions during the SFTP v3 handshake.

## Mount control frame

Before SFTP starts, the agent exchanges a versioned binary control body inside the
standard four-byte big-endian length frame. The body begins with protocol version,
message type, flags, a reserved zero byte, and codec ID. Four big-endian uint32-length
fields follow in order: account, home directory, peer metadata, and error. Version 1 uses
message types 1 (mount), 2 (ready), and 3 (error); codec IDs 0 (none) and 1
(`snappy-framed`). Flags bit 0 means read-only and bit 1 means Windows paths. The outer
service protocol version rejects incompatible peers before dispatch.

## Paths

The SFTP agent resolves relative names against its working directory. On Windows,
`C:\work` travels as `/C:/work` and `\\nas\share\work` as `/unc/nas/share/work`.
The explicit UNC prefix preserves the server and share when slash paths are cleaned.
See the [host path resolver](../scripts/patches/sftp.patch) and
[Windows mapping](../scripts/patches/sftp.patch).

## Mount metadata

Mount startup obtains the canonical root and its attributes together. Other servers receive
`REALPATH` followed by `STAT`. See [RealPathWithStat](../scripts/patches/sftp.patch).

Read-only file opens use [OpenWithStat](../scripts/patches/sftp.patch) to get a fresh handle and
its attributes in one reply. A server without the extension receives OPEN then FSTAT.
The mount caches the result by handle so replacing a pathname cannot change its identity.
See the [parallel read example](../tests/integration/mount_pipeline_test.go).

## Directory watches

When both peers offer `directory-watch@jay-waves.github.io` version 1, a mount can subscribe
to a directory and optionally drop a previous subscription in the same extended request.
The server replies with ordinary SFTP status. After a change, it sends a private type-210
packet with a zero ID and one path string. An empty path invalidates all cached metadata.
Events share the file stream's framing and compression. They do not complete requests or
occupy a request slot while the directory is idle. See the
[extension](../scripts/patches/sftp.patch) and [mount cache behavior](mount.md#change-notification-and-teardown).

## Request scheduling

The library lets a client admit requests before they take a reply slot or the send lock.
The mount uses this hook to reserve slots for metadata and small reads while bulk I/O is
in flight. See the [admission hook](../scripts/patches/sftp.patch) and
[mount scheduling policy](mount.md#request-scheduling-during-bulk-transfers).

## End markers

Mount peers opt in to end markers during the SFTP v3 handshake. The agent can attach EOF
to the last block of file data and EOL to the last batch of directory entries. Each marker
saves a request to confirm the end. File EOF applies to that read only, so a later read on
the same handle can see appended data. Unnegotiated sessions use ordinary v3 replies.

The extension follows the optional fields in the SFTP v6 draft's
[data response §9.3](https://datatracker.ietf.org/doc/html/draft-ietf-secsh-filexfer-13#section-9.3)
and [name response §9.4](https://datatracker.ietf.org/doc/html/draft-ietf-secsh-filexfer-13#section-9.4).
