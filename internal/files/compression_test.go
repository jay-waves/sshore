package files

import (
	"bytes"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/golang/snappy"
)

type memoryStream struct {
	bytes.Buffer
	writes int
}

func (s *memoryStream) Write(p []byte) (int, error) {
	s.writes++
	return s.Buffer.Write(p)
}

func (*memoryStream) Close() error { return nil }

func TestFilePacketsFlushAndRestartWithinStandardSnappyFraming(t *testing.T) {
	wire := new(memoryStream)
	if SFTPStream(wire, false) != wire {
		t.Fatal("plain SFTP changed the carrier")
	}
	stream := SFTPStream(wire, true).(*fileStream)
	standard := snappy.NewReader(wire)
	incompressible := make([]byte, fileBlock)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(incompressible)
	for _, payload := range [][]byte{nil, bytes.Repeat([]byte("file\n"), 16<<10), incompressible, {0xff, 0}} {
		header := []byte{0, 0, 0, 3, 'h'}
		before := wire.writes
		if err := stream.WriteSFTPPacket(header, payload); err != nil {
			t.Fatal(err)
		}
		if wire.writes != before+1 {
			t.Fatalf("one packet took %d transport writes", wire.writes-before)
		}
		got := make([]byte, len(header)+len(payload))
		if _, err := io.ReadFull(standard, got); err != nil || !bytes.Equal(got, append(header, payload...)) {
			t.Fatalf("standard Snappy reader could not read the entire packet at once: %v", err)
		}
		stream.written = 1 << 30 // exercise long-running mounts on the next packet
	}
	if _, err := stream.Write([]byte("checksum")); err != nil {
		t.Fatal(err)
	}
	wire.Bytes()[wire.Len()-1] ^= 1
	if _, err := io.ReadAll(standard); err == nil {
		t.Fatal("damaged file block passed the transport checksum")
	}
}
