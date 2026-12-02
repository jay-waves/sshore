package files

import (
	"io"

	"github.com/pkg/sftp/v2/packetstream"
)

// Copy and mount use the same SFTP payload limit on both ends of a connection.
const (
	SFTPDataLength  = 64 << 10
	CopyMaxInflight = 64

	MountReadAhead     = 128 << 10 // Maximum kernel read-ahead on FUSE.
	MountSmallReadSize = 4 << 10   // Small reads share the metadata window.
	// Keep room for browsing within the SFTP client's 64 pending requests.
	MountMetadataRequests = 8
	MountDataRequests     = 16
)

// NewSFTPWire applies the shared copy and mount resource limits.
func NewSFTPWire(stream io.ReadWriteCloser, metrics bool) *packetstream.Stream {
	return packetstream.New(stream, packetstream.Limits{
		PacketBytes: 1 << 20, Requests: 4096,
		DirectoryEntries: 100000, DirectoryBytes: 32 << 20,
	}, metrics)
}
