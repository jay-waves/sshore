//go:build !windows

package localfs

import (
	"path"
	"path/filepath"
)

// DecodePath translates an SFTP path into a native filesystem path.
func DecodePath(name string) (string, error) {
	if name == "" {
		name = "."
	}
	return toLocalPath(name)
}

// EncodePath translates an absolute native filesystem path for SFTP.
func EncodePath(name string) (string, error) {
	return path.Join("/", filepath.ToSlash(name)), nil
}

func encodeLinkTarget(name string) (string, error) { return name, nil }

// LocalPath resolves a client path against WorkDir.
func (h *ServerHandler) LocalPath(name string) (string, error) { return h.toLocalPath(name) }
