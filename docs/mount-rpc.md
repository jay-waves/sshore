# Mount RPC v1

The [exporter](../mount/mount_server.cpp) accepts an experimental protocol alongside
[SFTP](sftp.md). The [probe](../tests/mount/rpc_probe.cpp) and benchmark opt in.
Existing mounts continue to speak SFTP. Both share rooted filesystem operations and access checks.

## Operation mapping

| Operation | SFTP v3 requests and extensions | RPC semantics |
| --- | --- | --- |
| HELLO | INIT, VERSION, limits, mount-v1 | Select one version and root per stream |
| LOOKUP | STAT, LSTAT, FSTAT, REALPATH, realpath-stat, READLINK | Select path, link, handle, canonical path or link target |
| LIST | OPENDIR, READDIR until EOF, CLOSE | Stream names with attributes and a final marker under one ID |
| OPEN | OPEN, open-stat, FSTAT, MKDIR | Access, create, exclusive, truncate and append flags. Return handle and attributes together for files |
| READ | READ, DATA, EOF, end-markers | Positional block with optional end marker |
| WRITE | WRITE, STATUS | Positional or append, acknowledge after all bytes are written |
| SETATTR | SETSTAT, FSETSTAT, update-stat | Apply selected fields and return attributes from the same object |
| REMOVE | REMOVE, RMDIR | Require the caller's file or directory type |
| RENAME | RENAME, posix-rename | Explicit replacement policy |
| SYNC | fsync | Wait for the writable handle's barrier |
| MOUNTED | mount-v1 | Announce the mount point to the launcher |
| SPACE | statvfs | Read volume counters for a path |
| MATCH | match-sha256 | Compare a path against a 32-byte digest |
| WATCH | directory-watch | Subscribe and optionally evict an old directory in one request |
| CLOSE | CLOSE | Retire a connection-local file handle after pending reads |

The first implementation keeps the existing big-endian frame, opaque handles, attribute
fields and result codes to share the exporter directly. No SFTP client library participates
in the RPC exchange. A frame carries a 32-bit remaining length, a byte opcode and a 32-bit
request ID. HELLO uses ID 1, a selector string and a byte requesting directory notifications.
Use an empty selector locally, access letter plus root for direct mounts, or peer for reverse
mounts. READY returns the mount identity string and a 32-bit watch availability flag.
Only read-only RPC sessions may subscribe. ID zero is reserved for directory changes.
An empty path invalidates all subscriptions. Drain buffered events before using cached
metadata, even between exchanges. Never switch protocols midstream.

The [operation codes](../mount/fs_rpc.hpp) and [Capy exchange](../mount/fs_rpc_client.hpp)
define the wire format. Strings have a 32-bit byte length. A file OPEN sends flags, mode
and path. A directory creation sends the directory flag and path. LOOKUP sends a byte
selector and target. REMOVE and RENAME prefix their paths with one boolean byte for
directory and replacement respectively. SETATTR sends options, target and selected
attribute fields. The handle option selects an open file instead of a path.

Each LIST page contains a count followed by name and attribute records. Only LAST or an
error ends the request. A snapshot carries size, mode, access time and modification time
in the exporter's existing format. READ and WRITE use handle, 64-bit offset and either
length or a byte string. SYNC and CLOSE take a single handle.

## Scheduling and consistency

- Follow [READDIRPLUS](https://www.rfc-editor.org/rfc/rfc1813#section-3.3.17) and send
  attributes with each name. Keep the cursor on the exporter. Bound each page and let
  stream backpressure limit outstanding bytes. Discard incomplete listings on error.
- Pipeline up to 64 requests of 256 KiB per batch (16 MiB). Match replies by ID, including
  out-of-order reads. Drain reads before mutations, barriers and close. A successful write
  alone makes no durability promise.
- Treat a lost mutation reply as an unknown outcome. Never retry it automatically.
  Unlike [NFSv4.1 sessions](https://www.rfc-editor.org/rfc/rfc8881#section-2.10.6),
  v1 has no persistent replay cache. Discard handles and cached state on disconnect.
- Keep writable metadata uncached until invalidation is wired up. Do not infer EOF from
  cached size alone. A directory listing is not an atomic snapshot.

Before switching the OS adapters, verify cache invalidation and reverse announcements in
real mounts and cover compression. Compare directory latency, mixed operations,
large transfers and memory at realistic RTTs against the existing SFTP path.

The [stream scenario](../tests/integration/mount_server_test.go) drives a real exporter
through pipes. [Fragmentation tests](../tests/mount/fs_rpc.cpp) reorder replies and inject
malformed frames. The client permits one active batch per stream. A failed transport or
invalid frame retires the stream. A slow LIST currently delays subsequent operations.

## Comparison

Run `cmake --build --preset windows-x64 --target benchmark-mount-rpc` or use the
`linux-x64` preset. The benchmark pairs each uncached SFTP operation with the RPC client
against the same exporter, with a paced 2 MiB background read. RPC uses Capy stdio
while SFTP uses the mount pipe callbacks and negotiates Snappy. The fixture uses
incompressible data. This compares client paths, including scheduling overhead.
Watch workloads use read-only exports. The RPC benchmark waits for a notification and
checks the new size by lookup. The SFTP path checks the production metadata cache.
