//go:build !unix && !windows

package localfs

import (
	"errors"
	"os"
)

func removeLocalPath(name string, directory bool) error {
	info, err := os.Lstat(name)
	if err != nil {
		return err
	}
	if directory && !info.IsDir() {
		return errors.New("not a directory")
	}
	if !directory && info.IsDir() {
		return errors.New("is a directory")
	}
	return os.Remove(name)
}
