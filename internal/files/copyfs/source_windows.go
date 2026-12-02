//go:build windows

package copyfs

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

func openSourceFile(path string) (*os.File, error) {
	// Use an extended absolute path so native CreateFile retains os.Open's long
	// path support rather than imposing a new MAX_PATH restriction.
	native, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(native, `\\?\`) && !strings.HasPrefix(native, `\\.\`) {
		if strings.HasPrefix(native, `\\`) {
			native = `\\?\UNC\` + native[2:]
		} else {
			native = `\\?\` + native
		}
	}
	name, err := windows.UTF16PtrFromString(native)
	if err != nil {
		return nil, err
	}
	// Inspect the reparse point itself, rather than following a replacement link.
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

func openRootCopySource(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}

// Apply the timestamp to the private staging handle before publication.
func setCopyTime(file *os.File, modified time.Time) error {
	conn, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var timeErr error
	err = conn.Control(func(fd uintptr) {
		stamp := windows.NsecToFiletime(modified.UnixNano())
		timeErr = windows.SetFileTime(windows.Handle(fd), nil, nil, &stamp)
	})
	if err != nil {
		return err
	}
	return timeErr
}
