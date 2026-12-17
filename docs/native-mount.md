# Native read-only mount worker

Configure the native CMake preset with `-DSSHO_MOUNT=ON` and build target `ssho-mount`.
Linux requires fuse3 development files and fusermount3. Windows uses ssho-native and WinFsp.
CMake fetches [pinned dependencies](../native/cmake/MountDependencies.cmake) for caching.

Run the worker directly. The public mount command still uses Go.

```
ssho-mount --ssh-host host --ssh-port 22 --user alice --known-hosts known_hosts \
  --auth publickey --identity-file id_ecdsa --secret-stdin \
  --remote-root /srv/files --mount-point /mnt/files
```

Supply one passphrase line on stdin, empty for an unencrypted key. On Windows use a drive
letter like X: and keep stdin open until unmount. On Linux use fusermount3 -u /mnt/files.

The worker shares SSH setup with tunnel and opens the standard SFTP subsystem directly.
It requires a trusted remote tree. The root is a path prefix, not a security boundary.
Only regular files and directories are supported. Use stable data for cache testing.

## Native SFTP requests

Both workers use [libssh](../native/cmake/Libssh.cmake). Windows uses Mbed TLS with an
[SRW lock adapter](../native/mbedtls/threads_windows.c). Linux uses OpenSSL.

The [read coroutine](../native/mount_sftp.cpp) submits up to eight 64 KiB blocks per batch.
It respects smaller server limits, drains speculative replies after short reads and waits
for socket readiness on SSH_AGAIN. A session serves one batch at a time. Queued metadata
operations and reads up to 4 KiB take priority between batches. Metadata calls are synchronous.

Directory entries populate the [attribute cache](../native/mount_cache.hpp). A dense hash
table indexes paths and a list tracks usage. At capacity, each new path evicts the least
recently used entry. The cache holds 1,024 paths of up to 4,096 bytes each. Both positive
and missing entries expire one second after insertion or refresh. Hits preserve the deadline.

The mount caches one 4–128 KiB read per session, scoped to its open handle. It encodes
[Snappy frames](../native/snappy_frame.cpp) with 64 KiB chunks and masked CRC32C.
A failed checksum discards the window and triggers a fresh read. The standard SFTP subsystem
carries ordinary SFTP packets. Wire compression still requires the Go worker's negotiation.

## Test without mounting

Build the probe from a configured tree, then run the [integration scenario](../tests/integration/mount_native_test.go)
from the repository root. The probe uses the worker's SSH and SFTP code with a local Go server.
It checks overlapping reads, EOF, seeking, metadata request counts, LRU eviction, expiry
and Snappy interoperability with Go in both directions.

```sh
cmake --build dist/native-linux-x64 --target ssho-sftp-probe
SSHO_SFTP_PROBE="$PWD/dist/native-linux-x64/ssho-sftp-probe" \
  go run ./scripts go test -tags integration ./tests/integration -run '^TestNativeMountPipeline$'
```

On Windows use the windows-x64 build directory and the .exe suffix.
