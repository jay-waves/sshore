package sftp

import (
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// Only paths below the selected subtree reach SFTP. Each ancestor is a
// synthetic directory exposing the next component and no remote siblings.
func (f *backendFS) volumePath(name string) (string, *mirrorDirectory, error) {
	p, err := ftpWindowsPath(name)
	if err != nil || f.mirrorPrefix == "" {
		return p, nil, err
	}
	parent := ""
	for part := range strings.SplitSeq(f.mirrorPrefix, "/") {
		if p == "" {
			return "", &mirrorDirectory{self: mirrorInfo(parent), child: mirrorInfo(part)}, nil
		}
		head, rest, _ := strings.Cut(p, "/")
		if head != part && !(f.windowsPaths && strings.EqualFold(head, part)) {
			return "", nil, windows.STATUS_OBJECT_NAME_NOT_FOUND
		}
		parent, p = part, rest
	}
	return p, nil, nil
}

func (f *backendFS) mutablePath(name string) (string, error) {
	p, dir, err := f.volumePath(name)
	if dir != nil || (f.mirrorPrefix != "" && p == "" && err == nil) {
		return "", windows.STATUS_ACCESS_DENIED
	}
	return p, err
}

type mirrorInfo string

func (i mirrorInfo) Name() string     { return string(i) }
func (mirrorInfo) Size() int64        { return 0 }
func (mirrorInfo) Mode() os.FileMode  { return os.ModeDir | 0555 }
func (mirrorInfo) ModTime() time.Time { return time.Unix(0, 0) }
func (mirrorInfo) IsDir() bool        { return true }
func (mirrorInfo) Sys() any           { return nil }

type mirrorDirectory struct {
	self, child mirrorInfo
}

func (d *mirrorDirectory) Stat() (os.FileInfo, error) { return d.self, nil }

// WinFsp requests the full directory on each enumeration.
func (d *mirrorDirectory) Readdir(int) ([]os.FileInfo, error) { return []os.FileInfo{d.child}, nil }
func (*mirrorDirectory) Close() error                         { return nil }
func (*mirrorDirectory) Sync() error                          { return nil }
func (*mirrorDirectory) Seek(offset int64, whence int) (int64, error) {
	if offset == 0 && (whence == io.SeekStart || whence == io.SeekCurrent) {
		return 0, nil
	}
	return 0, windows.STATUS_INVALID_PARAMETER
}
func (*mirrorDirectory) Read([]byte) (int, error) { return 0, windows.STATUS_FILE_IS_A_DIRECTORY }
func (*mirrorDirectory) ReadAt([]byte, int64) (int, error) {
	return 0, windows.STATUS_FILE_IS_A_DIRECTORY
}
func (*mirrorDirectory) Write([]byte) (int, error)          { return 0, windows.STATUS_ACCESS_DENIED }
func (*mirrorDirectory) WriteAt([]byte, int64) (int, error) { return 0, windows.STATUS_ACCESS_DENIED }
func (*mirrorDirectory) Truncate(int64) error               { return windows.STATUS_ACCESS_DENIED }
