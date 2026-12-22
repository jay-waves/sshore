package ssh

import (
	"encoding/binary"
	"fmt"
	"io"
)

// ControlProtocolVersion is shared by dial endpoints, daemons and clients.
// Increment only for incompatible wire changes. Zero means no version was sent.
const ControlProtocolVersion uint32 = 7

// ReadControlFrame consumes exactly one length-prefixed body, leaving any
// following binary protocol on the same stream.
func ReadControlFrame(r io.Reader, limit int) ([]byte, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	size := int64(binary.BigEndian.Uint32(header[:]))
	if size > int64(limit) {
		return nil, controlFrameLimit(limit)
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return body, nil
}

// WriteControlFrame sends the length and body together in one write.
func WriteControlFrame(w io.Writer, body []byte, limit int) error {
	if len(body) > limit {
		return controlFrameLimit(limit)
	}
	frame := make([]byte, 4, 4+len(body))
	binary.BigEndian.PutUint32(frame, uint32(len(body)))
	return WriteFull(w, append(frame, body...))
}

func controlFrameLimit(limit int) error { return fmt.Errorf("control frame exceeds %d bytes", limit) }

func WriteFull(w io.Writer, data []byte) error {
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
