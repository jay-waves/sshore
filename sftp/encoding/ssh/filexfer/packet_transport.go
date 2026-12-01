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
	if _, err := w.Write(header); err != nil {
		return fmt.Errorf("write packet header: %w", err)
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return fmt.Errorf("write packet payload: %w", err)
		}
	}
	return nil
}
