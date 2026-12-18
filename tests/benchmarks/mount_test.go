//go:build linux || windows

package benchmarks

import (
	"bytes"
	"context"
	"encoding/binary"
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
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

func BenchmarkMountWireDataFrame(b *testing.B) {
	const id = 1
	data := make([]byte, mnt.SFTPDataLength)
	for _, upload := range []bool{false, true} {
		name := "read"
		var request sshfx.PacketMarshaller = &sshfx.ReadPacket{Handle: "bulk", Length: uint32(len(data))}
		var reply sshfx.PacketMarshaller = &sshfx.DataPacket{Data: data}
		if upload {
			name = "write"
			request = &sshfx.WritePacket{Handle: "bulk", Data: data}
			reply = &sshfx.StatusPacket{}
		}
		b.Run(name, func(b *testing.B) {
			requestHeader, requestBody, err := request.MarshalPacket(id, nil)
			if err != nil {
				b.Fatal(err)
			}
			replyHeader, replyBody, err := reply.MarshalPacket(id, nil)
			if err != nil {
				b.Fatal(err)
			}
			frame := append(replyHeader, replyBody...)
			buffer := make([]byte, binary.BigEndian.Uint32(frame[:4]))
			var reader bytes.Reader
			wire := mnt.NewSFTPWire(benchmarkWireStream{Reader: &reader, Writer: io.Discard}, false)
			b.ReportAllocs()
			for b.Loop() {
				reader.Reset(frame)
				if err := wire.WriteSFTPPacket(requestHeader, requestBody); err != nil {
					b.Fatal(err)
				}
				var received sshfx.RawPacket
				if err := received.ReadSSHFXPFrom(wire, buffer, uint32(len(buffer))); err != nil {
					b.Fatal(err)
				}
				if received.RequestID != id || received.PacketType != sshfx.PacketType(frame[4]) {
					b.Fatal("unexpected reply")
				}
			}
		})
	}
}

type benchmarkWireStream struct {
	io.Reader
	io.Writer
}

func (benchmarkWireStream) Close() error { return nil }

func BenchmarkMountResponsiveness(b *testing.B) {
	for _, scheduled := range []bool{false, true} {
		mode := "shared-window"
		if scheduled {
			mode = "reserved-windows"
		}
		for _, operation := range []string{"readdir", "open-small-read", "watch-ack", "watch-change"} {
			b.Run(mode+"/"+operation, func(b *testing.B) {
				benchmarkMountDuringDownload(b, scheduled, operation)
			})
		}
	}
}

func benchmarkMountDuringDownload(b *testing.B, scheduled bool, operation string) {
	root := filepath.ToSlash(b.TempDir())
	const block = 2 * mnt.SFTPDataLength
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
	go func() { _ = mnt.ServeNative(b.Context(), worker, root, carrier) }()
	data := conn
	const watchDir = "/"
	changed := make(chan string, 1)
	watch := sftp.WithDirectoryChanges(func(dir string) {
		select {
		case changed <- dir:
		default:
		}
	})
	wire := mnt.NewSFTPWire(data, false)
	opts := []sftp.ClientOption{sftp.WithMaxDataLength(mnt.SFTPDataLength), sftp.WithEndMarkers(), watch}
	if scheduled {
		// Keep the interactive window free while bulk readers saturate the carrier.
		bulkSlots := make(chan struct{}, 8)
		opts = append(opts, sftp.WithMaxInflight(32+cap(bulkSlots)),
			sftp.WithDispatchAdmission(func(closed, cancel <-chan struct{}, request sshfx.PacketMarshaller) (func(), func(), error) {
				read, ok := request.(*sshfx.ReadPacket)
				if !ok || read.Length <= 4096 {
					return nil, nil, nil
				}
				select {
				case bulkSlots <- struct{}{}:
					return nil, func() { <-bulkSlots }, nil
				case <-closed:
					return nil, nil, io.ErrClosedPipe
				case <-cancel:
					return nil, nil, context.Canceled
				}
			}))
	}
	client, err := sftp.NewClientPipe(b.Context(), wire, wire, opts...)
	if err != nil {
		b.Fatal(err)
	}
	defer client.Close()
	bulk, err := client.Open("/bulk")
	if err != nil {
		b.Fatal(err)
	}
	defer bulk.Close()

	if operation == "watch-change" {
		if err := client.WatchDirectory(b.Context(), watchDir, ""); err != nil {
			b.Fatal(err)
		}
	}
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
		case "watch-change":
			if err := os.Chtimes(root+"/small", started, started); err != nil {
				b.Fatal(err)
			}
			select {
			case dir := <-changed:
				if dir != watchDir {
					b.Fatalf("unexpected changed directory %q", dir)
				}
			case <-time.After(5 * time.Second):
				b.Fatal("directory change timed out")
			}
		case "watch-ack":
			ctx, cancel := context.WithTimeout(b.Context(), 3*time.Second)
			err := client.WatchDirectory(ctx, watchDir, "")
			cancel()
			if err != nil {
				b.Fatal(err)
			}
		}
		latencies = append(latencies, time.Since(started))
	}
	elapsed := time.Since(start)
	bulkBytes := carrier.bulkWritten.Load() - startBytes
	b.StopTimer()
	slices.Sort(latencies)
	p95 := (95*len(latencies)+99)/100 - 1
	b.ReportMetric(float64(latencies[p95])/float64(time.Millisecond), "p95-ms")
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
	if c.bulkBytes >= mnt.SFTPDataLength {
		c.bulkBytes -= mnt.SFTPDataLength
		time.Sleep(2 * time.Millisecond)
	}
	n, err := c.Conn.Write(p)
	c.bulkWritten.Add(uint64(n))
	c.firstData()
	return n, err
}
