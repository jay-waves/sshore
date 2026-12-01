//go:build !windows
// +build !windows

package localfs

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
)

// EncodePath translates an absolute native filesystem path for SFTP.
func EncodePath(name string) (string, error) {
	return path.Join("/", filepath.ToSlash(name)), nil
}

func encodeLinkTarget(name string) (string, error) { return name, nil }

func (h *ServerHandler) openfile(path string, flag int, mod fs.FileMode) (*File, error) {
	f, err := os.OpenFile(path, flag, mod)
	if err != nil {
		return nil, err
	}

	return &File{
		File: f,
		srv:  h,

		filename: path,
		handle:   fmt.Sprint(h.handles.Add(1)),
	}, nil
}
