# Experimental Linux mount backend

On amd64 Linux, build with Go from go.mod, a C compiler, pkg-config and libfuse3
development headers. Fedora provides the headers in `fuse3-devel`. Mounting also
requires `/dev/fuse` and `fusermount3` from `fuse3`.

```bash
CGO_ENABLED=1 go run ./scripts go build -tags libfuse -o /tmp/ssho-libfuse ./cmd/sshore
CGO_ENABLED=1 go run ./scripts go test -tags libfuse ./...
```

Use the resulting binary for the mount worker as well as the CLI. An existing daemon
may still run workers from its own installation. The default and release builds use go-fuse.

The [low-level callbacks](../internal/mnt/sftp/lowlevel_linux.c) submit requests to
[Go](../internal/mnt/sftp/lowlevel_linux.go). The session loop can receive the next
request while a goroutine waits for SFTP. Write buffers and names are copied before
the callback returns. The backend tracks kernel lookup references separately from
open handles and waits for pending replies before destroying the session.

Compare both builds with the same server, transport, cache state and workload.
Include small random reads and metadata operations to measure cgo overhead as well
as parallel transfers. No speedup is assumed.
