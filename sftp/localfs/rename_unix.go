//go:build !windows
// +build !windows

package localfs

import (
	"errors"
	"io/fs"
	"os"
)

func renameNoReplace(oldpath, newpath string) error {
	if _, err := os.Lstat(newpath); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			return fs.ErrExist
		}
		return err
	}
	return os.Rename(oldpath, newpath)
}

func posixRename(oldpath, newpath string) error {
	return os.Rename(oldpath, newpath)
}
