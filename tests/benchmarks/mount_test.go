//go:build linux || windows

package benchmarks

import (
	"bytes"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/jay-waves/sshore/tests/internal/mountfixture"
)

const clientBlock = 64 << 10

func BenchmarkMountResponsiveness(b *testing.B) {
	for _, operation := range []string{"stat", "readdir", "open-small-read", "watch-ack", "watch-change"} {
		b.Run(operation, func(b *testing.B) {
			benchmarkNative(b, operation)
		})
	}
}

// Pace the byte stream independently of pipe and packet boundaries.
type pacedMountReplies struct {
	net.Conn
	bulkBytes int
}

func (c *pacedMountReplies) Write(p []byte) (int, error) {
	c.bulkBytes += len(p)
	for c.bulkBytes >= clientBlock {
		c.bulkBytes -= clientBlock
		time.Sleep(2 * time.Millisecond)
	}
	return c.Conn.Write(p)
}

// The native probe measures the foreground operation while a second thread
// keeps reading through the same SFTP session and paced reply stream.
func benchmarkNative(b *testing.B, operation string) {
	log := mountfixture.RunProbe(b, operation, b.N, func(c net.Conn) net.Conn {
		return &pacedMountReplies{Conn: c}
	})
	var elapsed, p50, p95, p99, bulk int64
	if _, err := fmt.Fscan(bytes.NewReader(log), &elapsed, &p50, &p95, &p99, &bulk); err != nil {
		b.Fatalf("mount metrics: %s", log)
	}
	b.ReportMetric(float64(elapsed)/float64(b.N), "ns/op")
	b.ReportMetric(float64(p50)/1e6, "p50-ms")
	b.ReportMetric(float64(p95)/1e6, "p95-ms")
	b.ReportMetric(float64(p99)/1e6, "p99-ms")
	b.ReportMetric(float64(bulk)*1e9/float64(elapsed)/(1024*1024), "bulk-MiB/s")
}
