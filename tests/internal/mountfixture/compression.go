package mnt

import (
	"bufio"
	"io"

	"github.com/golang/snappy"
)

const (
	SnappyFramed = "snappy-framed"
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
	encoder *snappy.Writer
	out     *bufio.Writer
}

// SFTPStream keeps the standard 64 KiB Snappy framing and CRC on both file endpoints.
// Writes are synchronous. Closing the carrier must interrupt a blocked request.
func SFTPStream(c io.ReadWriteCloser, enabled bool) io.ReadWriteCloser {
	if !enabled {
		return c
	}
	// Room for a full file block, SFTP header and Snappy framing in one
	// transport write, including when the block is sent uncompressed.
	out := bufio.NewWriterSize(c, fileBlock+128)
	return &fileStream{Reader: snappy.NewReader(c), Closer: c, encoder: snappy.NewBufferedWriter(out), out: out}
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
	if _, err := s.encoder.Write(header); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := s.encoder.Write(payload); err != nil {
			return err
		}
	}
	if err := s.encoder.Flush(); err != nil {
		return err
	}
	return s.out.Flush()
}
