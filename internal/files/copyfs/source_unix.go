//go:build linux || (darwin && arm64)

package copyfs

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func openSourceFile(path string) (*os.File, error) {
	// Nonblocking open prevents a replacement FIFO from waiting for a writer
	// before OpenSource can reject its type. The returned handle never follows
	// a replacement symlink and cannot leak across exec.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func openRootCopySource(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
}

// Apply the timestamp to the private staging handle before publication.
func setCopyTime(file *os.File, modified time.Time) error {
	conn, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var timeErr error
	err = conn.Control(func(fd uintptr) {
		stamp := unix.NsecToTimeval(modified.UnixNano())
		timeErr = unix.Futimes(int(fd), []unix.Timeval{stamp, stamp})
	})
	if err != nil {
		return err
	}
	return timeErr
}
