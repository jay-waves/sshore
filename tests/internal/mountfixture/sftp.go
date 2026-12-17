package mnt

import (
	"io"

	"github.com/pkg/sftp/v2/packetstream"
)

const SFTPDataLength = 64 << 10

// NewSFTPWire applies the SFTP resource limits used by mounts.
func NewSFTPWire(stream io.ReadWriteCloser, metrics bool) *packetstream.Stream {
	return packetstream.New(stream, packetstream.Limits{
		PacketBytes: 1 << 20, Requests: 4096,
		DirectoryEntries: 100000, DirectoryBytes: 32 << 20,
	}, metrics)
}
