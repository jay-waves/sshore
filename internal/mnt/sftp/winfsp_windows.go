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
	v := &volume{backend: f, pool: pool}
	unmount, err := mountWinFSP(p, f.readOnly, v)
	if err != nil {
		pool.close()
		return nil, fmt.Errorf("WinFsp mount %q: %w", *p, err)
	}
	return &ftpWindowsMount{unmount: unmount, done: make(chan struct{}), cleanup: pool.close}, nil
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
func ftpWindowsError(e error) windows.NTStatus {
	if e == nil {
		return 0
	}
	if code, ok := e.(windows.NTStatus); ok {
		return code
	}
	if e == windows.ERROR_INVALID_NAME {
		return windows.STATUS_OBJECT_NAME_INVALID
	}
	if errors.Is(e, io.EOF) {
		return windows.STATUS_END_OF_FILE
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
func (f *volume) OpenFile(p string, flags int, perm os.FileMode, metadata bool) (*ftpWindowsFile, error) {
	p, dir, e := f.backend.volumePath(p)
	if e != nil {
		return nil, e
	}
	if dir != nil {
		if flags&(os.O_CREATE|os.O_TRUNC|os.O_APPEND|os.O_WRONLY|os.O_RDWR) != 0 {
			return nil, windows.STATUS_ACCESS_DENIED
		}
		return &ftpWindowsFile{mirror: dir}, nil
	}
	if metadata && f.backend.live == nil {
		return f.pool.acquire(p)
	}
	h, e := f.backend.openWithMetadata(p, flags, perm, true)
	if e != nil {
		return nil, e
	}
	return &ftpWindowsFile{fileHandle: h}, nil
}
func (f *volume) Stat(p string) (os.FileInfo, error) {
	p, dir, e := f.backend.volumePath(p)
	if e != nil {
		return nil, e
	}
	if dir != nil {
		return dir.self, nil
	}
	return f.backend.stat(p)
}
func (f *volume) Mkdir(p string, perm os.FileMode) error {
	p, e := f.backend.mutablePath(p)
	if e != nil {
		return e
	}
	return f.backend.mkdir(p, perm)
}
func (f *volume) Remove(p string) error {
	p, e := f.backend.mutablePath(p)
	if e != nil {
		return e
	}
	return f.backend.remove(p, removeByType)
}
func (f *volume) Rename(a, b string) error {
	a, e := f.backend.mutablePath(a)
	if e != nil {
		return e
	}
	b, e = f.backend.mutablePath(b)
	if e != nil {
		return e
	}
	return f.backend.rename(a, b)
}

// Only data opens own their SFTP handle. Leases pin the original file across
// replacement, and synthetic mirror directories never reach the remote server.
type ftpWindowsFile struct {
	*fileHandle
	lease      *ftpWindowsMetadataEntry
	mirror     *mirrorDirectory
	appendOnly bool
	directory  bool
}

func (f *ftpWindowsFile) stat() (os.FileInfo, error) {
	if f.mirror != nil {
		return f.mirror.self, nil
	}
	return f.cachedStat()
}

func (v *volume) closeFile(f *ftpWindowsFile) error {
	if f.lease != nil {
		v.pool.release(f.lease)
		return nil
	}
	if f.mirror != nil {
		return nil
	}
	return f.Close()
}

func CheckPlatform() error { return checkWinFSP() }

func ftpWindowsTime(v uint64) time.Time {
	t := windows.Filetime{LowDateTime: uint32(v), HighDateTime: uint32(v >> 32)}
	return time.Unix(0, t.Nanoseconds())
}

// The adapter supplies the current path under its rename lock. Regular files
// retain their SFTP handle even when another process replaces that path.
func (f *ftpWindowsFile) setBasicInfo(attrs uint32, access, write uint64) (os.FileInfo, error) {
	if err := f.fs.writable(); err != nil {
		return nil, err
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
	if err := f.fs.setAttributes(f.path, f.fileHandle, update); err != nil {
		return nil, err
	}
	if f.handle == nil {
		return f.fs.statPath(f.path)
	}
	return f.cachedStat()
}

func (f *volume) Volume() (uint64, uint64, string, error) {
	s, err := f.backend.cachedCapacity(f.backend.root)
	if err != nil {
		return 0, 0, "", err
	}
	return s.Blocks * s.FragmentSize, s.BlocksAvail * s.FragmentSize, f.backend.volumeLabel, nil
}

func (f *volume) Observe(op fspOperation) func() {
	if f.backend.metrics == nil {
		return nil
	}
	var event ftpCallback
	switch op {
	case opOpen:
		event = ftpCallbackOpen
	case opCreate:
		event = ftpCallbackCreate
	case opClose:
		event = ftpCallbackClose
	case opRename:
		event = ftpCallbackRename
	case opSetBasic:
		event = ftpCallbackSetBasicInfo
	case opList:
		event = ftpCallbackReadDirectory
	case opGetInfo:
		event = ftpCallbackGetFileInfo
	default:
		return nil
	}
	return f.backend.metrics.observe(event)
}
