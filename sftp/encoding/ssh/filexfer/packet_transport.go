package sshfx

import (
	"fmt"
	"io"
)

// PacketWriter writes the header (including the length field) and payload of
// one packet in order. Its slices are borrowed and must not be retained.
type PacketWriter interface {
	WriteSFTPPacket(header, payload []byte) error
}

// PacketFilter inspects or replaces a received packet. The slice begins at
// the packet type, after the validated length field, and must not be retained.
type PacketFilter interface {
	FilterSFTPPacket(packet []byte) ([]byte, error)
}

// WritePacketParts sends a marshaled packet without joining its header and payload.
func WritePacketParts(w io.Writer, header, payload []byte) error {
	if writer, ok := w.(PacketWriter); ok {
		if err := writer.WriteSFTPPacket(header, payload); err != nil {
			return fmt.Errorf("write packet: %w", err)
		}
		return nil
	}
	if len(payload) > 0 {
		if vector, ok := w.(interface{ WriteBuffers([][]byte) (int, error) }); ok {
			n, err := vector.WriteBuffers([][]byte{header, payload})
			if err == nil && n != len(header)+len(payload) {
				err = io.ErrShortWrite
			}
			return err
		}
	}
	if err := writePacketPart(w, header); err != nil {
		return fmt.Errorf("write packet header: %w", err)
	}
	if err := writePacketPart(w, payload); err != nil {
		return fmt.Errorf("write packet payload: %w", err)
	}
	return nil
}

func writePacketPart(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n <= 0 || n > len(p) {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}
