package localfs

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"golang.org/x/sys/windows"

	"github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

func removeLocalPath(name string, directory bool) error {
	native, err := windowsPathUTF16(name)
	if err != nil {
		return err
	}
	if directory {
		return windows.RemoveDirectory(native)
	}
	return windows.DeleteFile(native)
}

func bitsToDrives(bitmap uint32) []string {
	var drive rune = 'a'
	var drives []string

	for bitmap != 0 && drive <= 'z' {
		if bitmap&1 == 1 {
			drives = append(drives, string(drive)+":")
		}

		drive++
		bitmap >>= 1
	}

	return drives
}

func getDrives() ([]string, error) {
	mask, err := windows.GetLogicalDrives()
	if err != nil {
		return nil, &os.SyscallError{Syscall: "GetLogicalDrives", Err: err}
	}
	return bitsToDrives(mask), nil
}

type winRoot struct {
	filename string
	handle   string

	mtime uint32

	entries []*sshfx.NameEntry
}

func (h *ServerHandler) newWinRoot() (f *winRoot, myErr error) {
	drives, err := getDrives()
	if err != nil {
		return nil, err
	}

	var entries []*sshfx.NameEntry
	for _, drive := range drives {
		fi, err := os.Stat(drive + `\`)
		if err != nil {
			return nil, err
		}

		attrs := fileInfoToAttrs(fi)

		entry := &sshfx.NameEntry{
			Filename: drive,
			Attrs:    *attrs,
		}

		entry.Longname = sftp.FormatLongname(entry, h)

		entries = append(entries, entry)
	}

	return &winRoot{
		filename: "/",
		handle:   fmt.Sprint(h.handles.Add(1)),

		mtime: uint32(time.Now().Unix()),

		entries: entries,
	}, nil
}

func (f *winRoot) Close() error {
	for i := range f.entries {
		f.entries[i] = nil
	}
	f.entries = nil
	return nil
}

func (f *winRoot) Name() string {
	return "/"
}

func (f *winRoot) Handle() string {
	return f.handle
}

func (f *winRoot) Stat() (*sshfx.Attributes, error) {
	attrs := new(sshfx.Attributes)
	attrs.SetSize(0)
	attrs.SetACModTime(f.mtime, f.mtime)
	attrs.SetPermissions(0555)
	return attrs, nil
}

func (f *winRoot) ReadDir(maxDataLen uint32) ([]*sshfx.NameEntry, error) {
	var ret []*sshfx.NameEntry

	size := 4

	for len(f.entries) > 0 {
		entry := f.entries[0]

		if size+entry.MarshalSize() > int(maxDataLen) {
			return ret, nil
		}

		f.entries[0] = nil // clear the pointer before shifting it out.
		f.entries = f.entries[1:]

		ret = append(ret, entry)
	}

	return ret, io.EOF
}

func (f *winRoot) SetStat(_ *sshfx.Attributes) error {
	return fs.ErrPermission
}

func (f *winRoot) ReadAt(_ []byte, _ int64) (int, error) {
	return 0, fs.ErrPermission
}

func (f *winRoot) WriteAt(_ []byte, _ int64) (int, error) {
	return 0, fs.ErrPermission
}

func (f *winRoot) Sync() error {
	return fs.ErrPermission
}

type fileDir interface {
	sftp.FileHandler
	sftp.DirHandler
}

func (h *ServerHandler) openfile(path string, flag int, mode fs.FileMode) (fileDir, error) {
	if path == windowsDriveList {
		return h.newWinRoot()
	}

	f, err := openSharedFile(path, flag, mode)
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
