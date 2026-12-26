//go:build linux || windows

package benchmarks

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jay-waves/sshore/tests/internal/mountfixture"
	sftp "github.com/pkg/sftp/v2"
)

const clientBlock = 64 << 10

// Keep the ordinary Go client as a baseline for the native worker.
func BenchmarkMountResponsiveness(b *testing.B) {
	for _, operation := range []string{"stat", "readdir", "open-small-read", "watch-ack", "watch-change"} {
		b.Run(operation, func(b *testing.B) {
			if operation == "watch-change" || operation == "watch-ack" {
				benchmarkNativeWatch(b, operation)
				return
			}
			benchmarkMountDuringDownload(b, operation)
		})
	}
}

func benchmarkMountDuringDownload(b *testing.B, operation string) {
	root := filepath.ToSlash(b.TempDir())
	const block = 2 * clientBlock
	if err := os.WriteFile(root+"/bulk", make([]byte, 32*block), 0600); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(root+"/small", []byte("short document"), 0600); err != nil {
		b.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer listener.Close()
	conn, err := (&net.Dialer{}).DialContext(b.Context(), "tcp", listener.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()
	peer, err := listener.Accept()
	if err != nil {
		b.Fatal(err)
	}
	defer peer.Close()
	firstData := make(chan struct{})
	carrier := &pacedMountReplies{Conn: peer, firstData: sync.OnceFunc(func() { close(firstData) })}
	worker := os.Getenv("SSHO_FS_SERVER")
	if worker == "" {
		b.Skip("set SSHO_FS_SERVER to the ssho-export executable")
	}
	go func() { _ = mountfixture.ServeNative(b.Context(), worker, root, carrier) }()
	client, err := sftp.NewClientPipe(b.Context(), conn, conn, sftp.WithMaxDataLength(clientBlock))
	if err != nil {
		b.Fatal(err)
	}
	defer client.Close()
	bulk, err := client.Open("/bulk")
	if err != nil {
		b.Fatal(err)
	}
	defer bulk.Close()

	var readers sync.WaitGroup
	stop := make(chan struct{})
	defer func() { close(stop); readers.Wait() }()
	for worker := range 32 {
		readers.Go(func() {
			buf := make([]byte, block)
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, err := bulk.ReadAt(buf, int64(worker*block))
				if err != nil {
					b.Error(err)
					return
				}
			}
		})
	}
	select {
	case <-firstData:
	case <-time.After(5 * time.Second):
		b.Fatal("bulk reads did not reach the server")
	}

	latencies := make([]time.Duration, 0, b.N)
	startBytes := carrier.bulkWritten.Load()
	b.ResetTimer()
	start := time.Now()
	for range b.N {
		started := time.Now()
		switch operation {
		case "stat":
			if info, err := client.Stat("/small"); err != nil || info.Size() != 14 {
				b.Fatalf("stat small file: %v, %v", info, err)
			}
		case "readdir":
			if entries, err := client.ReadDir("/"); err != nil || len(entries) != 2 {
				b.Fatalf("read directory: %d entries, %v", len(entries), err)
			}
		case "open-small-read":
			small, err := client.Open("/small")
			if err != nil {
				b.Fatal(err)
			}
			var buf [14]byte
			_, readErr := io.ReadFull(small, buf[:])
			closeErr := small.Close()
			if readErr != nil || closeErr != nil || string(buf[:]) != "short document" {
				b.Fatalf("read small file: %q, %v, %v", buf, readErr, closeErr)
			}
		}
		latencies = append(latencies, time.Since(started))
	}
	elapsed := time.Since(start)
	bulkBytes := carrier.bulkWritten.Load() - startBytes
	b.StopTimer()
	slices.Sort(latencies)
	for _, p := range []int{50, 95, 99} {
		index := (p*len(latencies)+99)/100 - 1
		b.ReportMetric(float64(latencies[index])/float64(time.Millisecond), fmt.Sprintf("p%d-ms", p))
	}
	b.ReportMetric(float64(bulkBytes)/elapsed.Seconds()/(1024*1024), "bulk-wire-MiB/s")
}

// The local TCP buffers let the client pipeline requests. Pacing large
// replies models competition for a shared bottleneck without slowing metadata.
type pacedMountReplies struct {
	net.Conn
	firstData   func()
	bulkBytes   int
	bulkWritten atomic.Uint64
}

func (c *pacedMountReplies) Write(p []byte) (int, error) {
	if len(p) < 16<<10 {
		return c.Conn.Write(p)
	}
	c.bulkBytes += len(p)
	if c.bulkBytes >= clientBlock {
		c.bulkBytes -= clientBlock
		time.Sleep(2 * time.Millisecond)
	}
	n, err := c.Conn.Write(p)
	c.bulkWritten.Add(uint64(n))
	c.firstData()
	return n, err
}

// The native probe measures the foreground operation while a second thread
// keeps reading through the same SFTP session and paced reply stream.
func benchmarkNativeWatch(b *testing.B, operation string) {
	log := mountfixture.RunWatch(b, operation, b.N, func(c net.Conn) net.Conn {
		return &pacedMountReplies{Conn: c, firstData: func() {}}
	})
	var elapsed, p95, bulk int64
	if _, err := fmt.Fscan(bytes.NewReader(log), &elapsed, &p95, &bulk); err != nil {
		b.Fatalf("watch metrics: %s", log)
	}
	b.ReportMetric(float64(elapsed)/float64(b.N), "ns/op")
	b.ReportMetric(float64(p95)/1e6, "p95-ms")
	b.ReportMetric(float64(bulk)*1e9/float64(elapsed)/(1024*1024), "bulk-MiB/s")
}
