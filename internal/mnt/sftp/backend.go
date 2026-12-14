package sftp

import (
	"context"
	"errors"
	"fmt"
	"io"

	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jay-waves/sshore/internal/mnt"
	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
	"github.com/pkg/sftp/v2/encoding/ssh/filexfer/openssh"
)

// The mount backend uses SFTP handles directly: writes wait for server replies,
// with no local write-back spool or automatic replay. Remote paths use POSIX
// separators on every client OS. The selected root is a navigation root, not a
// remote security sandbox: symlinks and the authenticated account's permissions
// determine remote access. Directory handles hold one bounded snapshot; reopening
// may reuse a short-lived mount cache. Native adapters own OS-specific names, attributes and errors.

type backendFS struct {
	live          *liveMount
	client        *sftp.Client
	root          string
	volumeLabel   string
	mirrorPrefix  string
	windowsPaths  bool
	readOnly      bool
	cache         ftpMetadataCache
	metrics       *ftpCallbackMetrics
	notifications *ftpNotifications
	prefetch      *directoryPrefetch
}

func (f *backendFS) resolveRoot(remote string) (string, error) {
	resolved, info, err := f.client.RealPathWithStat(remote)
	if err != nil {
		return "", fmt.Errorf("remote directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("remote path is not a directory")
	}
	if !f.readOnly {
		for _, extension := range []*sshfx.ExtensionPair{openssh.ExtensionPOSIXRename(), openssh.ExtensionFSync()} {
			if !f.client.HasExtension(extension) {
				return "", fmt.Errorf("writable mounts require SFTP extension %s; use --read-only or update the server", extension.Name)
			}
		}
	}
	f.root = path.Clean(resolved)
	return resolved, nil
}

func (f *backendFS) remotePath(name string) (string, error) {
	if strings.ContainsRune(name, 0) {
		return "", os.ErrInvalid
	}
	for p := range strings.SplitSeq(name, "/") {
		if p == ".." {
			return "", os.ErrPermission
		}
	}
	return mnt.WirePath(f.root, path.Clean("/"+name), f.windowsPaths), nil
}
func (f *backendFS) writable() error {
	if f.readOnly {
		return syscall.EROFS
	}
	return nil
}
func (f *backendFS) stat(name string) (os.FileInfo, error) {
	p, e := f.remotePath(name)
	if e != nil {
		return nil, e
	}
	return f.statPath(p)
}

func (f *backendFS) statPath(p string) (os.FileInfo, error) {
	v, err := f.loadMetadata(context.Background(), ftpCacheKey{kind: ftpStatKey, name: p}, false)
	return v.info, err
}

// SFTP sets access and modification times together. Fetch only the values
// the caller omitted, reusing any attributes already read for this change.
type ftpAttributeUpdate struct {
	size         *int64
	mode         *os.FileMode
	readOnly     *bool // Windows projects the read-only attribute onto permission bits.
	atime, mtime *time.Time
}

func ftpAccessTime(info os.FileInfo) time.Time {
	if attrs, ok := info.Sys().(*sshfx.Attributes); ok && attrs.HasACModTime() {
		atime, _ := attrs.GetACModTime()
		return time.Unix(int64(atime), 0)
	}
	return info.ModTime()
}

func (f *backendFS) setAttributes(p string, opened *fileHandle, update ftpAttributeUpdate) error {
	if f.live != nil {
		if opened != nil {
			return opened.fs.setAttributes(p, opened, update)
		}
		backend, err := f.live.backend()
		if err != nil {
			return err
		}
		return backend.setAttributes(p, opened, update)
	}
	paths := []string{p}
	var handle *sftp.File
	if opened != nil {
		handle = opened.handle
		if handle != nil && opened.path != p {
			paths = append(paths, opened.path)
		}
	}
	defer f.cache.beginMutation(paths...)()
	stat := func() (os.FileInfo, error) { return f.client.Stat(p) }
	if handle != nil {
		stat = handle.Stat
	}
	if update.size != nil {
		size := *update.size
		var err error
		switch {
		case handle != nil:
			err = handle.Truncate(size)
		case opened != nil:
			return syscall.EISDIR
		default:
			err = f.client.Truncate(p, size)
		}
		if err != nil {
			return err
		}
	}

	var info os.FileInfo
	mode := update.mode
	if update.readOnly != nil {
		var err error
		info, err = stat()
		if err != nil {
			return err
		}
		if !info.IsDir() {
			perm := info.Mode().Perm()
			if *update.readOnly {
				perm &^= 0222
			} else {
				perm |= 0200
			}
			if perm != info.Mode().Perm() {
				mode = &perm
			}
		}
	}
	if mode != nil {
		var err error
		if handle != nil {
			err = handle.Chmod(*mode)
		} else {
			err = f.client.Chmod(p, *mode)
		}
		if err != nil {
			return err
		}
	}

	// SFTP v3 sets both timestamps in one request.
	atime, mtime := update.atime, update.mtime
	if atime == nil && mtime == nil {
		return nil
	}
	if (atime == nil || mtime == nil) && info == nil {
		var err error
		info, err = stat()
		if err != nil {
			return err
		}
	}
	if atime == nil {
		value := ftpAccessTime(info)
		atime = &value
	}
	if mtime == nil {
		value := info.ModTime()
		mtime = &value
	}
	if handle != nil {
		return handle.Chtimes(*atime, *mtime)
	}
	return f.client.Chtimes(p, *atime, *mtime)
}

func (f *backendFS) mkdir(name string, mode os.FileMode) error {
	if f.live != nil {
		backend, err := f.live.backend()
		if err != nil {
			return err
		}
		return backend.mkdir(name, mode)
	}
	if e := f.writable(); e != nil {
		return e
	}
	p, e := f.remotePath(name)
	if e != nil {
		return e
	}
	defer f.cache.beginMutation(p)()
	if e = f.client.Mkdir(p, mode.Perm()); e != nil {
		return e
	}
	return f.client.Chmod(p, mode.Perm())
}

// A remote symlink must never resolve into the local machine outside the
// mount. Rewrite absolute targets within the selected remote tree to relative
// paths; reject escaping links. The SFTP account can still follow links remotely.
func (f *backendFS) readlink(name string) (string, error) {
	if f.live != nil {
		backend, err := f.live.backend()
		if err != nil {
			return "", err
		}
		return backend.readlink(name)
	}
	p, e := f.remotePath(name)
	if e != nil {
		return "", e
	}
	target, e := f.client.ReadLink(p)
	if e != nil {
		return "", e
	}
	parent := path.Dir(p)
	resolved := target
	if !path.IsAbs(resolved) {
		resolved = path.Join(parent, resolved)
	}
	resolved = path.Clean(resolved)
	root := f.root
	if resolved != root && !strings.HasPrefix(resolved, strings.TrimSuffix(root, "/")+"/") {
		return "", syscall.EACCES
	}
	relative, e := filepath.Rel(filepath.FromSlash(mnt.MirrorPath(parent, f.windowsPaths)), filepath.FromSlash(mnt.MirrorPath(resolved, f.windowsPaths)))
	if e != nil {
		return "", syscall.EIO
	}
	return relative, nil
}

type removeKind uint8

const (
	removeFile removeKind = iota
	removeDirectory
	removeByType // The native callback supplies only a name.
)

func (f *backendFS) remove(name string, kind removeKind) error {
	if f.live != nil {
		backend, err := f.live.backend()
		if err != nil {
			return err
		}
		return backend.remove(name, kind)
	}
	if e := f.writable(); e != nil {
		return e
	}
	p, e := f.remotePath(name)
	if e != nil {
		return e
	}
	if p == f.root {
		return os.ErrPermission
	}
	if kind == removeByType {
		// Query the link itself immediately before deletion. A stale directory
		// snapshot could select the wrong operation after a replacement.
		info, err := f.client.LStat(p)
		if err != nil {
			return err
		}
		if info.IsDir() {
			kind = removeDirectory
		}
	}
	defer f.cache.beginMutation(p)()
	if kind == removeDirectory {
		return f.client.RemoveDirectory(p)
	}
	return f.client.RemoveFile(p)
}
func (f *backendFS) rename(old, new string) error {
	if f.live != nil {
		backend, err := f.live.backend()
		if err != nil {
			return err
		}
		return backend.rename(old, new)
	}
	if e := f.writable(); e != nil {
		return e
	}
	a, e := f.remotePath(old)
	if e != nil {
		return e
	}
	b, e := f.remotePath(new)
	if e != nil {
		return e
	}
	if a == f.root || b == f.root {
		return os.ErrPermission
	}
	defer f.cache.beginMutation(a, b)()
	// Require the atomic overwrite extension at connection setup for writable
	// mounts. Never emulate replacement by deleting the destination first.
	return f.client.Rename(a, b)
}
func (f *backendFS) open(name string, flags int, mode os.FileMode) (*fileHandle, error) {
	return f.openWithMetadata(name, flags, mode, false)
}

func (f *backendFS) openWithMetadata(name string, flags int, mode os.FileMode, cached bool) (*fileHandle, error) {
	if f.live != nil {
		backend, err := f.live.backend()
		if err != nil {
			return nil, err
		}
		return backend.openWithMetadata(name, flags, mode, cached)
	}
	writing := flags&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0
	if writing {
		if e := f.writable(); e != nil {
			return nil, e
		}
	}
	p, e := f.remotePath(name)
	if e != nil {
		return nil, e
	}
	mutates := flags&(os.O_CREATE|os.O_TRUNC) != 0
	if mutates {
		defer f.cache.beginMutation(p)()
	}
	var info os.FileInfo
	// Reuse path metadata for read-only opens and WinFsp's preceding
	// attribute query. A data open always obtains its own remote handle.
	if !writing || (cached && !mutates) {
		info, e = f.statPath(p)
	} else {
		info, e = f.client.Stat(p)
	}
	if e != nil && (!errors.Is(e, os.ErrNotExist) || flags&os.O_CREATE == 0) {
		return nil, e
	}
	if e == nil {
		if info.IsDir() && !writing {
			return &fileHandle{fs: f, path: p}, nil
		}
		if err := mountedRegularFile(info); err != nil {
			return nil, err
		}
	}
	if !writing {
		return f.openReadOnly(p)
	}
	file, e := f.openRegular(p, flags, mode, e == nil)
	if e != nil {
		return nil, e
	}
	return &fileHandle{handle: file, fs: f, path: p}, nil
}

// Open and seed attributes from the same handle. A rename or notification
// during the round trip must not repopulate invalidated metadata.
func (f *backendFS) openReadOnly(p string) (*fileHandle, error) {
	started, epoch := time.Now(), f.cache.handleEpoch.Load()
	file, info, err := f.client.OpenWithStat(p)
	if err != nil {
		return nil, err
	}
	if err := mountedRegularFile(info); err != nil {
		_ = file.Close()
		return nil, err
	}
	h := &fileHandle{handle: file, fs: f, path: p}
	v := statCacheValue(p, info)
	v.key, v.expires = h.statCacheKey(), started.Add(ftpMetadataTTL)
	f.cache.mu.Lock()
	if epoch == f.cache.handleEpoch.Load() {
		f.cache.storeLocked(v)
	}
	f.cache.mu.Unlock()
	return h, nil
}

func mountedRegularFile(info os.FileInfo) error {
	if info.IsDir() {
		return syscall.EISDIR
	}
	if !info.Mode().IsRegular() {
		return syscall.ENOTSUP
	}
	return nil
}

func (f *backendFS) openRegular(p string, flags int, mode os.FileMode, exists bool) (*sftp.File, error) {
	if flags&os.O_CREATE == 0 {
		return f.client.OpenFile(p, flags, mode.Perm())
	}
	// Create exclusively before applying the locally requested mode. The
	// host umask can mask bits, and an existing file keeps its permissions.
	exclusive := flags&os.O_EXCL != 0
	existingFlags := flags &^ os.O_CREATE
	if exists && !exclusive {
		file, err := f.client.OpenFile(p, existingFlags, mode.Perm())
		if !errors.Is(err, os.ErrNotExist) {
			return file, err
		}
	}
	file, err := f.client.OpenFile(p, flags|os.O_EXCL, mode.Perm())
	if err != nil {
		// SFTP v3 servers can report an existing target as a generic failure.
		mayExist := errors.Is(err, os.ErrExist) || errors.Is(err, sshfx.StatusFailure)
		if exclusive || !mayExist {
			return nil, err
		}
		info, statErr := f.client.Stat(p)
		if statErr != nil {
			return nil, err
		}
		if typeErr := mountedRegularFile(info); typeErr != nil {
			return nil, typeErr
		}
		return f.client.OpenFile(p, existingFlags, mode.Perm())
	}
	if err = file.Chmod(mode.Perm()); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

type fileHandle struct {
	handle *sftp.File // nil for path-based directory handles
	fs     *backendFS
	path   string
	mu     sync.Mutex
	dir    *ftpDirectory
	closed bool
}

func (f *fileHandle) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	f.fs.cache.mu.Lock()
	if e := f.fs.cache.entries[f.statCacheKey()]; e != nil {
		f.fs.cache.removeLocked(e)
	}
	f.fs.cache.mu.Unlock()
	f.dir = nil
	if f.handle == nil {
		return nil
	}
	return f.handle.Close()
}
func (f *fileHandle) Stat() (os.FileInfo, error) {
	if f.handle == nil {
		return f.fs.client.Stat(f.path)
	}
	return f.handle.Stat()
}

// Handle-scoped keys preserve the identity of an open file across rename or
// replacement. Windows polls these handles independently of path metadata.
func (f *fileHandle) statCacheKey() ftpCacheKey {
	return ftpCacheKey{kind: ftpHandleKey, name: path.Dir(f.path), file: f}
}
func (f *fileHandle) cachedStat() (os.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, os.ErrClosed
	}
	// SFTP directory handles here are path-based snapshots. WinFsp reopens
	// them for enumeration, so use ordinary path metadata and its query.
	if f.handle == nil {
		return f.fs.statPath(f.path)
	}
	v, err := f.fs.loadMetadata(context.Background(), f.statCacheKey(), false)
	return v.info, err
}

func (f *fileHandle) Readdir(n int) ([]os.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, os.ErrClosed
	}
	if f.handle != nil {
		return nil, syscall.ENOTDIR
	}
	if f.dir == nil {
		dir, e := f.fs.openDirectory(f.path)
		if e != nil {
			return nil, e
		}
		f.dir = &dir
	}
	if n > 0 && !f.dir.hasNext() {
		return nil, io.EOF
	}
	return f.dir.take(n), nil
}
func (f *fileHandle) Read(b []byte) (int, error) {
	if f.handle == nil {
		return 0, syscall.EISDIR
	}
	return f.handle.Read(b)
}
func (f *fileHandle) ReadAt(b []byte, o int64) (int, error) {
	if f.handle == nil {
		return 0, syscall.EISDIR
	}
	return f.handle.ReadAt(b, o)
}
func (f *fileHandle) Write(b []byte) (int, error) {
	if e := f.fs.writable(); e != nil {
		return 0, e
	}
	if f.handle == nil {
		return 0, syscall.EISDIR
	}
	defer f.fs.cache.beginMutation(f.path)()
	return f.handle.Write(b)
}
func (f *fileHandle) WriteAt(b []byte, o int64) (int, error) {
	if e := f.fs.writable(); e != nil {
		return 0, e
	}
	if f.handle == nil {
		return 0, syscall.EISDIR
	}
	defer f.fs.cache.beginMutation(f.path)()
	return f.handle.WriteAt(b, o)
}
func (f *fileHandle) Seek(o int64, w int) (int64, error) {
	if f.handle == nil {
		return 0, syscall.EISDIR
	}
	return f.handle.Seek(o, w)
}
func (f *fileHandle) Truncate(n int64) error {
	if e := f.fs.writable(); e != nil {
		return e
	}
	if f.handle == nil {
		return syscall.EISDIR
	}
	return f.fs.setAttributes(f.path, f, ftpAttributeUpdate{size: &n})
}
func (f *fileHandle) Sync() error {
	if f.handle == nil || f.fs.readOnly {
		return nil
	}
	return f.handle.Sync()
}

func ftpErrno(err error) syscall.Errno {
	if err == nil {
		return 0
	}

	if errors.Is(err, sshfx.StatusOpUnsupported) {
		return syscall.ENOTSUP
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errno
	}
	if errors.Is(err, os.ErrNotExist) {
		return syscall.ENOENT
	}
	if errors.Is(err, os.ErrPermission) {
		return syscall.EACCES
	}
	if errors.Is(err, os.ErrExist) {
		return syscall.EEXIST
	}
	if errors.Is(err, os.ErrInvalid) {
		return syscall.EINVAL
	}
	if errors.Is(err, os.ErrClosed) {
		return syscall.EBADF
	}
	return syscall.EIO
}

// Each open listing has its own cursor over an immutable cached snapshot.
type ftpDirectory struct {
	entries []os.FileInfo
	offset  int
}

func (d *ftpDirectory) hasNext() bool { return d.offset < len(d.entries) }

func (d *ftpDirectory) take(n int) []os.FileInfo {
	end := len(d.entries)
	if n > 0 && n < end-d.offset {
		end = d.offset + n
	}
	entries := d.entries[d.offset:end]
	d.offset = end
	return entries
}

func (f *backendFS) openDirectory(p string) (ftpDirectory, error) {
	entries, err := f.readDirectory(p)
	if err != nil {
		return ftpDirectory{}, err
	}
	return ftpDirectory{entries: entries}, nil
}

func (f *backendFS) readDirectory(p string) ([]os.FileInfo, error) {
	if f.live != nil {
		backend, err := f.live.backend()
		if err != nil {
			return nil, err
		}
		return backend.readDirectory(p)
	}
	entries, err := f.loadDirectoryMode(context.Background(), p, false)
	// A foreground reader may have joined a speculative fetch that exhausted
	// its shorter deadline. Retry this read with the normal request deadline.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		entries, err = f.loadDirectoryMode(context.Background(), p, false)
	}
	if err == nil {
		f.prefetch.schedule(p, entries)
		if f.windowsPaths && p == "/" {
			drives := make([]os.FileInfo, len(entries))
			for i, entry := range entries {
				drives[i] = mirrorDriveInfo{entry}
			}
			entries = drives
		}
	}
	return entries, err
}

type mirrorDriveInfo struct{ os.FileInfo }

func (i mirrorDriveInfo) Name() string {
	return strings.TrimPrefix(mnt.MirrorPath(i.FileInfo.Name(), true), "/")
}
func (f *backendFS) loadDirectoryMode(ctx context.Context, p string, prefetch bool) ([]os.FileInfo, error) {
	v, err := f.loadMetadata(ctx, ftpCacheKey{kind: ftpDirectoryKey, name: p}, prefetch)
	return v.entries, err
}

func (f *backendFS) lstat(p string) (os.FileInfo, error) {
	v, err := f.loadMetadata(context.Background(), ftpCacheKey{kind: ftpLstatKey, name: p}, false)
	return v.info, err
}

// Capacity is advisory; local mutations invalidate it and remote changes age out.
func (f *backendFS) cachedCapacity(p string) (*openssh.StatVFSExtendedReplyPacket, error) {
	v, err := f.loadMetadata(context.Background(), ftpCacheKey{kind: ftpCapacityKey, name: p}, false)
	if err != nil {
		return nil, err
	}
	return v.capacity, v.capacityErr
}

func (f *backendFS) loadMetadata(ctx context.Context, key ftpCacheKey, speculative bool) (ftpCacheValue, error) {
	if f.live != nil {
		backend, err := f.live.backend()
		if err != nil {
			return ftpCacheValue{}, err
		}
		return backend.loadMetadata(ctx, key, speculative)
	}
	if !speculative {
		dir := key.parentDirectory()
		if key.kind == ftpDirectoryKey {
			dir = key.name
		}
		f.notifications.enqueue(dir)
	}
	return f.cache.loadMode(ctx, key, speculative, f.fetchMetadata)
}

// Foreground and background path queries use the same metadata source.
func (f *backendFS) fetchMetadata(ctx context.Context, key ftpCacheKey) (ftpCacheValue, error) {
	name := key.name
	switch key.kind {
	case ftpStatKey:
		info, err := f.client.Stat(name)
		return statCacheValue(name, info), err
	case ftpLstatKey:
		info, err := f.client.LStat(name)
		return statCacheValue(name, info), err
	case ftpDirectoryKey:
		dir, err := f.client.OpenDir(name)
		if err != nil {
			return ftpCacheValue{}, err
		}
		defer dir.Close()
		entries, err := dir.ReaddirContext(ctx, 0)
		if err != nil {
			return ftpCacheValue{}, err
		}
		return directoryValue(name, entries), nil
	case ftpCapacityKey:
		capacity, err := f.fetchCapacity(name)
		// Bound failed advisory probes too; callers receive the original error.
		return ftpCacheValue{capacity: capacity, capacityErr: err, bytes: 256 + len(name)}, nil
	case ftpHandleKey:
		info, err := key.file.Stat()
		return ftpCacheValue{info: info, bytes: 256 + ftpInfoBytes(info)}, err
	default:
		return ftpCacheValue{}, os.ErrInvalid
	}
}

func (f *backendFS) fetchCapacity(root string) (*openssh.StatVFSExtendedReplyPacket, error) {
	if f.windowsPaths && root == "/" {
		// The drive list has no single backing volume.
		return &openssh.StatVFSExtendedReplyPacket{BlockSize: 1, FragmentSize: 1, MaxNameLength: 255}, nil
	}
	if !f.client.HasExtension(openssh.ExtensionStatVFS()) {
		return nil, syscall.ENOTSUP
	}
	stat, err := f.client.StatVFS(root)
	if err != nil {
		return nil, err
	}
	if err := validateFTPCapacity(stat); err != nil {
		return nil, err
	}
	return stat, nil
}

func validateFTPCapacity(s *openssh.StatVFSExtendedReplyPacket) error {
	// Validate before narrowing FUSE fields or converting block counts to bytes.
	if s == nil || s.FragmentSize == 0 || s.BlockSize == 0 ||
		s.FragmentSize > math.MaxUint32 || s.BlockSize > math.MaxUint32 || s.MaxNameLength > math.MaxUint32 ||
		s.Blocks > math.MaxUint64/s.FragmentSize || s.BlocksFree > s.Blocks || s.BlocksAvail > s.BlocksFree {
		return syscall.EIO
	}
	return nil
}
