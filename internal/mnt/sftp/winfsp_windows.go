//go:build windows

package sftp

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jay-waves/sshore/internal/mnt"
	"github.com/jay-waves/sshore/internal/mnt/winfsp"
	"golang.org/x/sys/windows"
)

func ValidateMountpoint(p string) error {
	if p == "*:" {
		return fmt.Errorf("omit the mountpoint for automatic drive selection")
	}
	if isDriveLetter(p) {
		drives, err := windows.GetLogicalDrives()
		if err != nil {
			return err
		}
		if drives&driveBit(p) != 0 {
			return fmt.Errorf("drive %s is already in use", p)
		}
		return nil
	}
	if _, e := os.Lstat(p); !os.IsNotExist(e) {
		return fmt.Errorf("Windows mountpoint must be an unused drive letter or a nonexistent directory")
	}
	return nil
}

func isDriveLetter(p string) bool {
	return len(p) == 2 && p[1] == ':' && (p[0]&^0x20) >= 'A' && (p[0]&^0x20) <= 'Z'
}

func driveBit(p string) uint32 { return 1 << ((p[0] &^ 0x20) - 'A') }

type ftpWindowsMount struct {
	unmount func()
	done    chan struct{}
	once    sync.Once
	cleanup func()
}

func (m *ftpWindowsMount) Wait() { <-m.done }
func (m *ftpWindowsMount) Unmount() error {
	m.once.Do(func() { m.unmount(); m.cleanup(); close(m.done) })
	return nil
}
func mountFTP(f *backendFS, p *string) (nativeMount, error) {
	pool := &ftpWindowsMetadataPool{backend: f, entries: make(map[string]*ftpWindowsMetadataEntry)}
	adapter := &ftpWindowsFS{backend: f, pool: pool}
	unmount, err := winfsp.Mount(p, f.readOnly, adapter)
	if err != nil {
		pool.close()
		return nil, fmt.Errorf("WinFsp mount %q: %w", *p, err)
	}
	return &ftpWindowsMount{unmount: unmount, done: make(chan struct{}), cleanup: pool.close}, nil
}

type ftpWindowsFS struct {
	backend *backendFS
	pool    *ftpWindowsMetadataPool
}

func ftpWindowsPath(p string) (string, error) {
	p = strings.TrimPrefix(strings.ReplaceAll(p, `\`, "/"), "/")
	for part := range strings.SplitSeq(p, "/") {
		if part == "" {
			continue
		}
		if e := mnt.ValidateName(part); e != nil {
			return "", windows.ERROR_INVALID_NAME
		}
	}
	return p, nil
}
func ftpWindowsError(e error) error {
	if e == nil {
		return nil
	}
	if errors.Is(e, io.EOF) {
		return io.EOF
	}
	switch ftpErrno(e) {
	case syscall.ENOENT:
		return windows.STATUS_OBJECT_NAME_NOT_FOUND
	case syscall.EACCES, syscall.EPERM:
		return windows.STATUS_ACCESS_DENIED
	case syscall.EEXIST:
		return windows.STATUS_OBJECT_NAME_COLLISION
	case syscall.EROFS:
		return windows.STATUS_MEDIA_WRITE_PROTECTED
	case syscall.EISDIR:
		return windows.STATUS_FILE_IS_A_DIRECTORY
	case syscall.ENOTDIR:
		return windows.STATUS_NOT_A_DIRECTORY
	case syscall.EBADF:
		return windows.STATUS_INVALID_HANDLE
	case syscall.EINVAL:
		return windows.STATUS_INVALID_PARAMETER
	case syscall.ENOTSUP:
		return windows.STATUS_NOT_SUPPORTED
	default:
		return windows.STATUS_IO_DEVICE_ERROR
	}
}

// Metadata leases pin the SFTP file identity across cache expiry and rename.
func (f *ftpWindowsFS) OpenFile(p string, flags int, perm os.FileMode, metadata bool) (winfsp.File, error) {
	p, dir, e := f.backend.volumePath(p)
	if e != nil {
		return nil, e
	}
	if dir != nil {
		if flags&(os.O_CREATE|os.O_TRUNC|os.O_APPEND|os.O_WRONLY|os.O_RDWR) != 0 {
			return nil, windows.STATUS_ACCESS_DENIED
		}
		return dir, nil
	}
	if metadata && f.backend.live == nil {
		return f.pool.acquire(p)
	}
	h, e := f.backend.openWithMetadata(p, flags, perm, true)
	if e != nil {
		return nil, ftpWindowsError(e)
	}
	return &ftpWindowsFile{fileHandle: h}, nil
}
func (f *ftpWindowsFS) Stat(p string) (os.FileInfo, error) {
	p, dir, e := f.backend.volumePath(p)
	if e != nil {
		return nil, e
	}
	if dir != nil {
		return dir.Stat()
	}
	i, e := f.backend.stat(p)
	return i, ftpWindowsError(e)
}
func (f *ftpWindowsFS) Mkdir(p string, perm os.FileMode) error {
	p, e := f.backend.mutablePath(p)
	if e != nil {
		return e
	}
	return ftpWindowsError(f.backend.mkdir(p, perm))
}
func (f *ftpWindowsFS) Remove(p string) error {
	p, e := f.backend.mutablePath(p)
	if e != nil {
		return e
	}
	return ftpWindowsError(f.backend.remove(p, removeByType))
}
func (f *ftpWindowsFS) Rename(a, b string) error {
	a, e := f.backend.mutablePath(a)
	if e != nil {
		return e
	}
	b, e = f.backend.mutablePath(b)
	if e != nil {
		return e
	}
	return ftpWindowsError(f.backend.rename(a, b))
}

type ftpWindowsFile struct {
	*fileHandle
}

// Retain the open SFTP handle. Future cache invalidations and path-based
// directory queries must use its new location.
func (f *ftpWindowsFile) Renamed(name string) {
	local, err := f.fs.mutablePath(name)
	if err != nil {
		return
	}
	if p, err := f.fs.remotePath(local); err == nil {
		f.path = p
	}
}

func (f *ftpWindowsFile) Readdir(n int) ([]os.FileInfo, error) {
	list, e := f.fileHandle.Readdir(n)
	if e != nil {
		return nil, ftpWindowsError(e)
	}
	for _, i := range list {
		if e := mnt.ValidateName(i.Name()); e != nil {
			return nil, windows.ERROR_INVALID_NAME
		}
	}
	return list, nil
}

func (f *ftpWindowsFile) Stat() (os.FileInfo, error) {
	i, e := f.fileHandle.cachedStat()
	return i, ftpWindowsError(e)
}
func (f *ftpWindowsFile) ReadAt(b []byte, o int64) (int, error) {
	n, e := f.fileHandle.ReadAt(b, o)
	return n, ftpWindowsError(e)
}
func (f *ftpWindowsFile) WriteAt(b []byte, o int64) (int, error) {
	n, e := f.fileHandle.WriteAt(b, o)
	return n, ftpWindowsError(e)
}
func (f *ftpWindowsFile) Truncate(n int64) error {
	return ftpWindowsError(f.fileHandle.Truncate(n))
}
func (f *ftpWindowsFile) Sync() error  { return ftpWindowsError(f.fileHandle.Sync()) }
func (f *ftpWindowsFile) Close() error { return ftpWindowsError(f.fileHandle.Close()) }

func CheckPlatform() error { return winfsp.CheckMount() }

func ftpWindowsTime(v uint64) time.Time {
	t := windows.Filetime{LowDateTime: uint32(v), HighDateTime: uint32(v >> 32)}
	return time.Unix(0, t.Nanoseconds())
}

// The adapter supplies the current path under its rename lock. Regular files
// retain their SFTP handle even when another process replaces that path.
func (f *ftpWindowsFile) SetBasicInfo(name string, attrs uint32, access, write uint64) (os.FileInfo, error) {
	if err := f.fs.writable(); err != nil {
		return nil, ftpWindowsError(err)
	}
	p := f.path
	if name != "" {
		local, err := f.fs.mutablePath(name)
		if err != nil {
			return nil, err
		}
		p, err = f.fs.remotePath(local)
		if err != nil {
			return nil, ftpWindowsError(err)
		}
	} else if f.handle == nil {
		return nil, windows.STATUS_INVALID_HANDLE
	}
	var update ftpAttributeUpdate
	if attrs != windows.INVALID_FILE_ATTRIBUTES {
		readOnly := attrs&windows.FILE_ATTRIBUTE_READONLY != 0
		update.readOnly = &readOnly
	}
	if access != 0 {
		at := ftpWindowsTime(access)
		update.atime = &at
	}
	if write != 0 {
		mt := ftpWindowsTime(write)
		update.mtime = &mt
	}
	if update != (ftpAttributeUpdate{}) {
		if err := f.fs.setAttributes(p, f.fileHandle, update); err != nil {
			return nil, ftpWindowsError(err)
		}
	}
	if f.handle == nil {
		info, err := f.fs.statPath(p)
		return info, ftpWindowsError(err)
	}
	return f.Stat()
}

func (f *ftpWindowsFS) Volume() (uint64, uint64, string, error) {
	s, err := f.backend.cachedCapacity(f.backend.root)
	if err != nil {
		return 0, 0, "", ftpWindowsError(err)
	}
	return s.Blocks * s.FragmentSize, s.BlocksAvail * s.FragmentSize, f.backend.volumeLabel, nil
}

func (f *ftpWindowsFS) Observe(op winfsp.Operation) func() {
	if f.backend.metrics == nil {
		return nil
	}
	var event ftpCallback
	switch op {
	case winfsp.Open:
		event = ftpCallbackOpen
	case winfsp.Create:
		event = ftpCallbackCreate
	case winfsp.Close:
		event = ftpCallbackClose
	case winfsp.Rename:
		event = ftpCallbackRename
	case winfsp.SetBasic:
		event = ftpCallbackSetBasicInfo
	case winfsp.List:
		event = ftpCallbackReadDirectory
	case winfsp.GetInfo:
		event = ftpCallbackGetFileInfo
	default:
		return nil
	}
	return f.backend.metrics.observe(event)
}
