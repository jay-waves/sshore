package mnt

import (
	"io"

	"github.com/pkg/sftp/v2/packetstream"
)

// Mount client and server use the same SFTP payload limit.
const (
	SFTPDataLength = 64 << 10

	MountReadAhead     = 1 << 20 // Maximum kernel read-ahead on FUSE.
	MountSmallReadSize = 4 << 10 // Small reads share the metadata window.
	// Reserve independent reply slots for foreground work and up to 16 MiB of bulk data.
	MountMetadataRequests = 32
	MountDataRequests     = 256
)

// NewSFTPWire applies the SFTP resource limits used by mounts.
func NewSFTPWire(stream io.ReadWriteCloser, metrics bool) *packetstream.Stream {
	return packetstream.New(stream, packetstream.Limits{
		PacketBytes: 1 << 20, Requests: 4096,
		DirectoryEntries: 100000, DirectoryBytes: 32 << 20,
	}, metrics)
}
