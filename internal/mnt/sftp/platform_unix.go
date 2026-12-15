//go:build linux || (darwin && arm64)

package sftp

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
)

func CheckPlatform() error {
	if runtime.GOOS == "linux" {
		return nil
	}
	const helper = "/Library/Filesystems/macfuse.fs/Contents/Resources/mount_macfuse"
	if _, err := os.Stat(helper); err != nil {
		return fmt.Errorf("macFUSE mount helper unavailable; install macFUSE from https://macfuse.github.io/: %w", err)
	}
	return nil
}

// FUSE exposes remote modes/UIDs as the mounting user, while the SSH account
// remains the authority for remote access.

func ValidateMountpoint(p string) error {
	info, e := os.Lstat(p)
	if e != nil {
		return fmt.Errorf("mountpoint must be an existing empty directory: %w", e)
	}
	if !info.IsDir() {
		return fmt.Errorf("mountpoint must be a directory, not a symlink or file")
	}
	entries, e := os.ReadDir(p)
	if e != nil {
		return e
	}
	if len(entries) != 0 {
		return fmt.Errorf("mountpoint must be empty")
	}
	return nil
}
func ftpMode(i os.FileInfo) uint32 {
	m := uint32(i.Mode().Perm())
	switch {
	case i.IsDir():
		m |= syscall.S_IFDIR
	case i.Mode()&os.ModeSymlink != 0:
		m |= syscall.S_IFLNK
	case i.Mode().IsRegular():
		m |= syscall.S_IFREG
	default:
		m |= syscall.S_IFIFO
	}
	return m
}
