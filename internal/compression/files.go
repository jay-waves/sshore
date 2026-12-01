// Package compression encodes application data after its transport handshake.
package compression

import (
	"bufio"
	"io"

	"github.com/golang/snappy"
	"github.com/klauspost/compress/s2"
)

const (
	SnappyFramed = "snappy-framed"
	minBlock     = 256
	fileBlock    = 64 << 10 // maximum uncompressed chunk in Snappy framing
)

// FileCodec is the requested or accepted SFTP transport on the control channel.
func FileCodec(enabled bool) string {
	if enabled {
		return SnappyFramed
	}
	return ""
}

type fileStream struct {
	io.Reader
	io.Closer
	encoder *s2.Writer
	out     *bufio.Writer
	written int64
}

// Files keeps the standard 64 KiB Snappy framing and CRC on both file endpoints.
// Writes are synchronous. Closing the carrier must interrupt a blocked request.
func Files(c io.ReadWriteCloser, enabled bool) io.ReadWriteCloser {
	if !enabled {
		return c
	}
	// Room for a full file block, SFTP header and Snappy framing in one
	// transport write, including when the block is sent uncompressed.
	out := bufio.NewWriterSize(c, fileBlock+128)
	w := s2.NewWriter(out, s2.WriterSnappyCompat(), s2.WriterBlockSize(fileBlock),
		s2.WriterConcurrency(1), s2.WriterFlushOnWrite(),
		s2.WriterCustomEncoder(func(_, data []byte) int {
			if len(data) < minBlock {
				return 0
			}
			return -1
		}))
	return &fileStream{Reader: snappy.NewReader(c), Closer: c, encoder: w, out: out}
}

func (s *fileStream) Write(p []byte) (int, error) {
	if err := s.WriteSFTPPacket(p, nil); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush once per complete request or reply. A waiting reader may need even a
// one-packet exchange to make progress. File payloads get independent blocks.
func (s *fileStream) WriteSFTPPacket(header, payload []byte) error {
	// S2 records seek offsets even on pipes. Start a new standard Snappy
	// stream periodically to bound this unused index on long-lived mounts.
	if s.written >= 1<<30 {
		s.encoder.Reset(s.out)
		s.written = 0
	}
	if _, err := s.encoder.Write(header); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := s.encoder.Write(payload); err != nil {
			return err
		}
	}
	s.written += int64(len(header) + len(payload))
	return s.out.Flush()
}
