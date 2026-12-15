//go:build linux || (darwin && arm64)

package sftp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"runtime"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/jay-waves/sshore/internal/mnt"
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
func mountFTP(f *backendFS, point *string) (nativeMount, error) {
	p := *point
	timeout := time.Second
	if f.live != nil {
		timeout = 0
	}
	opts := &fs.Options{
		AttrTimeout: &timeout, EntryTimeout: &timeout,
		MountOptions: fuse.MountOptions{
			FsName: "ssho", Name: "ssho", DisableXAttrs: true,
			MaxReadAhead: mnt.MountReadAhead, MaxWrite: mnt.MountReadAhead,
			MaxBackground: 48, // Kernel requests can each span many SFTP blocks.
		},
	}
	if f.readOnly {
		opts.MountOptions.Options = []string{"ro"}
	}
	mounted, err := fs.Mount(p, &fuseNode{backend: f}, opts)
	var helper *exec.Error
	if runtime.GOOS == "linux" && errors.As(err, &helper) && errors.Is(err, os.ErrNotExist) && path.Base(helper.Name) == "fusermount" {
		return nil, fmt.Errorf("%w; install fuse3 on the machine creating the mount (Fedora: sudo dnf install fuse3)", err)
	}
	if err != nil {
		return nil, fmt.Errorf("FUSE mount %s: %w", p, err)
	}
	return mounted, nil
}

type fuseNode struct {
	fs.Inode
	backend *backendFS
}

func (n *fuseNode) name() string { return n.Path(nil) }
func (n *fuseNode) childName(name string) string {
	// Preserve the components until remotePath validates them.
	return n.name() + "/" + name
}
func (n *fuseNode) remote() (string, error) { return n.backend.remotePath(n.name()) }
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
func ftpAttr(i os.FileInfo, a *fuse.Attr) {
	a.Mode = ftpMode(i)
	a.Size = uint64(i.Size())
	a.Mtime = uint64(i.ModTime().Unix())
	a.Mtimensec = uint32(i.ModTime().Nanosecond())
	at := ftpAccessTime(i)
	a.Atime = uint64(at.Unix())
	a.Atimensec = uint32(at.Nanosecond())
	a.Ctime = a.Mtime
	a.Uid = uint32(os.Getuid())
	a.Gid = uint32(os.Getgid())
	a.Nlink = 1
	a.Blksize = 4096
	a.Blocks = (a.Size + 511) / 512
}
func (n *fuseNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	p, e := n.backend.remotePath(n.childName(name))
	if e != nil {
		return nil, ftpErrno(e)
	}
	i, e := n.backend.lstat(p)
	if e != nil {
		return nil, ftpErrno(e)
	}
	ftpAttr(i, &out.Attr)
	return n.NewInode(ctx, &fuseNode{backend: n.backend}, fs.StableAttr{Mode: ftpMode(i)}), 0
}
func (n *fuseNode) Getattr(ctx context.Context, h fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	f, _ := h.(*ftpFuseFile)
	var p string
	if f == nil {
		var err error
		p, err = n.remote()
		if err != nil {
			return ftpErrno(err)
		}
	}
	return n.getattrAt(p, f, out)
}

func (n *fuseNode) getattrAt(p string, f *ftpFuseFile, out *fuse.AttrOut) syscall.Errno {
	var i os.FileInfo
	var e error
	if f != nil {
		i, e = f.file.cachedStat()
	} else {
		i, e = n.backend.lstat(p)
	}
	if e != nil {
		return ftpErrno(e)
	}
	ftpAttr(i, &out.Attr)
	return 0
}
func (n *fuseNode) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	p, e := n.remote()
	if e != nil {
		return nil, ftpErrno(e)
	}
	dir, e := n.backend.openDirectory(p)
	if e != nil {
		return nil, ftpErrno(e)
	}
	return &ftpFuseDirStream{ftpDirectory: dir}, 0
}

type ftpFuseDirStream struct{ ftpDirectory }

func (d *ftpFuseDirStream) HasNext() bool { return d.hasNext() }
func (d *ftpFuseDirStream) Next() (fuse.DirEntry, syscall.Errno) {
	entry := d.take(1)[0]
	return fuse.DirEntry{Name: entry.Name(), Mode: ftpMode(entry), Off: uint64(d.offset)}, 0
}
func (d *ftpFuseDirStream) Close() { d.ftpDirectory = ftpDirectory{} }
func (d *ftpFuseDirStream) Seekdir(_ context.Context, off uint64) syscall.Errno {
	if off > uint64(len(d.entries)) {
		return syscall.EINVAL
	}
	d.offset = int(off)
	return 0
}

// Zero FUSE open flags use the kernel cache and invalidate cached data on reopen.
func (n *fuseNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	h, e := n.backend.open(n.name(), int(flags)&^syscall.O_NOFOLLOW, 0)
	if e != nil {
		return nil, 0, ftpErrno(e)
	}
	return &ftpFuseFile{file: h}, n.openFlags(), 0
}
func (n *fuseNode) openFlags() uint32 {
	if n.backend.live != nil {
		return fuse.FOPEN_DIRECT_IO
	}
	return 0
}

func (n *fuseNode) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	h, e := n.backend.open(n.childName(name), int(flags)|os.O_CREATE, os.FileMode(mode))
	if e != nil {
		return nil, nil, 0, ftpErrno(e)
	}
	i, e := h.Stat()
	if e != nil {
		h.Close()
		return nil, nil, 0, ftpErrno(e)
	}
	ftpAttr(i, &out.Attr)
	return n.NewInode(ctx, &fuseNode{backend: n.backend}, fs.StableAttr{Mode: ftpMode(i)}), &ftpFuseFile{file: h}, n.openFlags(), 0
}
func (n *fuseNode) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if e := n.backend.mkdir(n.childName(name), os.FileMode(mode)); e != nil {
		return nil, ftpErrno(e)
	}
	return n.Lookup(ctx, name, out)
}
func (n *fuseNode) Unlink(ctx context.Context, name string) syscall.Errno {
	return ftpErrno(n.backend.remove(n.childName(name), removeFile))
}
func (n *fuseNode) Rmdir(ctx context.Context, name string) syscall.Errno {
	return ftpErrno(n.backend.remove(n.childName(name), removeDirectory))
}
func (n *fuseNode) Rename(ctx context.Context, name string, parent fs.InodeEmbedder, newname string, flags uint32) syscall.Errno {
	if flags != 0 {
		return syscall.ENOTSUP
	}
	p, ok := parent.(*fuseNode)
	if !ok {
		return syscall.EXDEV
	}
	return ftpErrno(n.backend.rename(n.childName(name), p.childName(newname)))
}

func (n *fuseNode) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	target, err := n.backend.readlink(n.name())
	return []byte(target), ftpErrno(err)
}

func (n *fuseNode) Setattr(ctx context.Context, h fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	if e := n.backend.writable(); e != nil {
		return ftpErrno(e)
	}
	if _, ok := in.GetUID(); ok {
		return syscall.ENOTSUP
	}
	if _, ok := in.GetGID(); ok {
		return syscall.ENOTSUP
	}
	p, err := n.remote()
	if err != nil {
		return ftpErrno(err)
	}
	f, _ := h.(*ftpFuseFile)
	var opened *fileHandle
	if f != nil {
		opened = f.file
	}
	var update ftpAttributeUpdate
	if size, ok := in.GetSize(); ok {
		length := int64(size)
		update.size = &length
	}
	if mode, ok := in.GetMode(); ok {
		perm := os.FileMode(mode)
		update.mode = &perm
	}
	if at, ok := in.GetATime(); ok {
		update.atime = &at
	}
	if mt, ok := in.GetMTime(); ok {
		update.mtime = &mt
	}
	if err := n.backend.setAttributes(p, opened, update); err != nil {
		return ftpErrno(err)
	}
	return n.getattrAt(p, f, out)
}

type ftpFuseFile struct{ file *fileHandle }

func (f *ftpFuseFile) Read(ctx context.Context, b []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	n, e := f.file.ReadAt(b, off)
	if errors.Is(e, io.EOF) {
		e = nil
	}
	return fuse.ReadResultData(b[:n]), ftpErrno(e)
}
func (f *ftpFuseFile) Write(ctx context.Context, b []byte, off int64) (uint32, syscall.Errno) {
	n, e := f.file.WriteAt(b, off)
	return uint32(n), ftpErrno(e)
}
func (f *ftpFuseFile) Release(ctx context.Context) syscall.Errno { return ftpErrno(f.file.Close()) }
func (f *ftpFuseFile) Flush(ctx context.Context) syscall.Errno   { return 0 }
func (f *ftpFuseFile) Fsync(ctx context.Context, flags uint32) syscall.Errno {
	return ftpErrno(f.file.Sync())
}

var _ fs.NodeStatfser = (*fuseNode)(nil)

func (n *fuseNode) Statfs(_ context.Context, out *fuse.StatfsOut) syscall.Errno {
	p, err := n.remote()
	if err != nil {
		return ftpErrno(err)
	}
	s, err := n.backend.cachedCapacity(p)
	if err != nil {
		return ftpErrno(err)
	}
	*out = fuse.StatfsOut{Blocks: s.Blocks, Bfree: s.BlocksFree, Bavail: s.BlocksAvail,
		Files: s.Files, Ffree: s.FilesFree, Bsize: uint32(s.BlockSize), Frsize: uint32(s.FragmentSize), NameLen: uint32(s.MaxNameLength)}
	return 0
}
