package files

import (
	"io"

	"github.com/pkg/sftp/v2/packetstream"
)

// NewSFTPWire applies the shared copy and mount resource limits.
func NewSFTPWire(stream io.ReadWriteCloser, metrics bool) *packetstream.Stream {
	return packetstream.New(stream, packetstream.Limits{
		PacketBytes: 1 << 20, Requests: 4096,
		DirectoryEntries: 100000, DirectoryBytes: 32 << 20,
	}, metrics)
}
