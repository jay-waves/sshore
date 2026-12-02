package benchmarks

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/files"
	"github.com/jay-waves/sshore/internal/files/copyfs"
	sftp "github.com/pkg/sftp/v2"
)

// Fixed response latency preserves pipelining: sleeping in each Read/Write would
// instead serialize packets and measure an artificial bandwidth limit.
type latencyPacket struct {
	ready time.Time
	data  []byte
}
type latencyConn struct {
	net.Conn
	delay      time.Duration
	queue      chan latencyPacket
	stop, done chan struct{}
	once       sync.Once
}

func newLatencyConn(conn net.Conn, delay time.Duration) *latencyConn {
	c := &latencyConn{Conn: conn, delay: delay, queue: make(chan latencyPacket, 128), stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		for {
			select {
			case <-c.stop:
				return
			case p := <-c.queue:
				timer := time.NewTimer(time.Until(p.ready))
				select {
				case <-c.stop:
					timer.Stop()
					return
				case <-timer.C:
				}
				if err := writeFull(c.Conn, p.data); err != nil {
					c.shutdown()
					return
				}
			}
		}
	}()
	return c
}
func (c *latencyConn) Write(p []byte) (int, error) {
	packet := latencyPacket{time.Now().Add(c.delay), bytes.Clone(p)}
	select {
	case <-c.stop:
		return 0, net.ErrClosed
	case c.queue <- packet:
		return len(p), nil
	}
}
func (c *latencyConn) shutdown()    { c.once.Do(func() { close(c.stop); c.Conn.Close() }) }
func (c *latencyConn) Close() error { c.shutdown(); <-c.done; return nil }

func BenchmarkSFTPCopyLatency(b *testing.B) {
	for _, delay := range []time.Duration{20 * time.Millisecond, 80 * time.Millisecond} {
		for _, operation := range []string{"sequential-download", "download", "download-4KiB", "upload-verified"} {
			b.Run(delay.String()+"/"+operation, func(b *testing.B) {
				root := b.TempDir()
				size := 1 << 20
				if operation == "download-4KiB" {
					size = 4 << 10
				}
				data := bytes.Repeat([]byte("12345678"), size/8)
				name := filepath.ToSlash(filepath.Join(root, "source"))
				if err := os.WriteFile(name, data, 0600); err != nil {
					b.Fatal(err)
				}
				a, z := net.Pipe()
				conn := newLatencyConn(a, delay)
				go func() { copyfs.Serve(conn); conn.Close() }()
				b.Cleanup(func() { conn.Close() })
				b.SetBytes(int64(len(data)))
				if operation == "sequential-download" {
					benchmarkSequentialDownload(b, z, name, int64(len(data)))
					return
				}
				client, err := copyfs.OpenClient(b.Context(), z)
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { client.Close() })
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					switch operation {
					case "download", "download-4KiB":
						err = client.DownloadTo(name, sha256.New(), int64(len(data)), nil)
					case "upload-verified":
						b.StopTimer()
						source, openErr := copyfs.OpenSource(name)
						if openErr != nil {
							b.Fatal(openErr)
						}
						b.StartTimer()
						err = client.UploadFile(source, filepath.ToSlash(filepath.Join(root, fmt.Sprint(i))), time.Time{}, nil)
						source.Close()
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func benchmarkSequentialDownload(b *testing.B, stream io.ReadWriteCloser, name string, size int64) {
	b.Helper()
	wire := files.NewSFTPWire(stream, false)
	client, err := sftp.NewClientPipe(b.Context(), wire, wire)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { client.Close() })
	b.ResetTimer()
	for range b.N {
		file, err := client.Open(name)
		if err != nil {
			b.Fatal(err)
		}
		_, err = file.Stat()
		if err == nil {
			err = copyfs.CopyExactSize(sha256.New(), progressReader{Reader: file}, size)
		}
		file.Close()
		if err != nil {
			b.Fatal(err)
		}
	}
}

// progressReader preserves the sequential baseline's read path without progress.
type progressReader struct{ io.Reader }

func (r progressReader) Read(p []byte) (int, error) { return r.Reader.Read(p) }

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
