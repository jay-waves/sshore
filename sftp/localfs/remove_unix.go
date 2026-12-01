//go:build unix

package localfs

import "golang.org/x/sys/unix"

func removeLocalPath(name string, directory bool) error {
	if directory {
		return unix.Rmdir(name)
	}
	return unix.Unlink(name)
}
