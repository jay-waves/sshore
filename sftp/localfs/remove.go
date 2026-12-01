package localfs

import (
	"io/fs"

	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

func (h *ServerHandler) remove(name string, directory bool) error {
	if h.ReadOnly {
		return sshfx.StatusPermissionDenied
	}

	lpath, err := h.toLocalPath(name)
	if err != nil {
		return err
	}

	err = removeLocalPath(lpath, directory)
	if err == nil {
		return nil
	}
	if _, ok := err.(*fs.PathError); ok {
		return err
	}
	op := "remove"
	if directory {
		op = "rmdir"
	}
	return &fs.PathError{Op: op, Path: lpath, Err: err}
}
