package localfs

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
	"github.com/pkg/sftp/v2/encoding/ssh/filexfer/openssh"
)

// ServerHandler implements the sftp.ServerHandler interface using the local filesystem as the filesystem.
// NOTE: This is not normally a safe thing to expose.
type ServerHandler struct {
	sftp.UnimplementedServerHandler

	ReadOnly bool
	WorkDir  string

	handles atomic.Uint64
}

// Mkdir implements [sftp.ServerHandler].
func (h *ServerHandler) Mkdir(_ context.Context, req *sshfx.MkdirPacket) error {
	if h.ReadOnly {
		return sshfx.StatusPermissionDenied
	}

	lpath, err := h.toLocalPath(req.Path)
	if err != nil {
		return err
	}

	var perms sshfx.FileMode = 0777
	if req.Attrs.HasPermissions() {
		perms = req.Attrs.GetPermissions().ChmodPerm()
	}

	return os.Mkdir(lpath, fs.FileMode(perms))
}

// Remove implements [sftp.ServerHandler].
func (h *ServerHandler) Remove(_ context.Context, req *sshfx.RemovePacket) error {
	return h.remove(req.Path, false)
}

// Rename implements [sftp.ServerHandler].
func (h *ServerHandler) Rename(_ context.Context, req *sshfx.RenamePacket) error {
	if h.ReadOnly {
		return sshfx.StatusPermissionDenied
	}

	from, err := h.toLocalPath(req.OldPath)
	if err != nil {
		return err
	}

	to, err := h.toLocalPath(req.NewPath)
	if err != nil {
		return err
	}

	return renameNoReplace(from, to)
}

// POSIXRename implements [sftp.POSIXRenameServerHandler].
func (h *ServerHandler) POSIXRename(_ context.Context, req *openssh.POSIXRenameExtendedPacket) error {
	if h.ReadOnly {
		return sshfx.StatusPermissionDenied
	}

	from, err := h.toLocalPath(req.OldPath)
	if err != nil {
		return err
	}

	to, err := h.toLocalPath(req.NewPath)
	if err != nil {
		return err
	}

	return posixRename(from, to)
}

// Rmdir implements [sftp.ServerHandler].
func (h *ServerHandler) Rmdir(_ context.Context, req *sshfx.RmdirPacket) error {
	return h.remove(req.Path, true)
}

// SetStat implements [sftp.ServerHandler].
func (h *ServerHandler) SetStat(_ context.Context, req *sshfx.SetStatPacket) (err error) {
	if h.ReadOnly {
		return sshfx.StatusPermissionDenied
	}

	lpath, err := h.toLocalPath(req.Path)
	if err != nil {
		return err
	}

	if req.Attrs.HasSize() {
		sz := req.Attrs.GetSize()
		err = cmp.Or(os.Truncate(lpath, int64(sz)), err)
	}

	if req.Attrs.HasPermissions() {
		perms := req.Attrs.GetPermissions()
		err = cmp.Or(os.Chmod(lpath, fs.FileMode(perms.ChmodPerm())), err)
	}

	if req.Attrs.HasACModTime() {
		atime, mtime := req.Attrs.GetACModTime()
		err = cmp.Or(os.Chtimes(lpath, time.Unix(int64(atime), 0), time.Unix(int64(mtime), 0)), err)
	}

	if req.Attrs.HasUserGroup() {
		uid, gid := req.Attrs.GetUserGroup()
		err = cmp.Or(os.Chown(lpath, int(uid), int(gid)), err)
	}

	if len(req.Attrs.GetExtended()) > 0 && err == nil {
		return &sshfx.StatusPacket{
			StatusCode:   sshfx.StatusOpUnsupported,
			ErrorMessage: "unsupported setstat: extended attributes",
		}
	}

	return err
}

// Symlink implements [sftp.ServerHandler].
func (h *ServerHandler) Symlink(_ context.Context, req *sshfx.SymlinkPacket) error {
	if h.ReadOnly {
		return sshfx.StatusPermissionDenied
	}

	target, err := h.toLocalPath(req.TargetPath)
	if err != nil {
		return err
	}

	link, err := h.toLocalPath(req.LinkPath)
	if err != nil {
		return err
	}

	return os.Symlink(target, link)
}

// Hardlink implements [sftp.HardlinkServerHandler].
func (h *ServerHandler) Hardlink(_ context.Context, req *openssh.HardlinkExtendedPacket) error {
	if h.ReadOnly {
		return sshfx.StatusPermissionDenied
	}

	from, err := h.toLocalPath(req.OldPath)
	if err != nil {
		return err
	}

	to, err := h.toLocalPath(req.NewPath)
	if err != nil {
		return err
	}

	return os.Link(from, to)
}

func fileInfoToAttrs(fi fs.FileInfo) *sshfx.Attributes {
	attrs := new(sshfx.Attributes)
	setFileInfoAttrs(attrs, fi)
	return attrs
}

func setFileInfoAttrs(attrs *sshfx.Attributes, fi fs.FileInfo) {
	attrs.SetSize(uint64(fi.Size()))
	attrs.SetPermissions(sshfx.FromGoFileMode(fi.Mode()))

	mtime := uint32(fi.ModTime().Unix())
	attrs.SetACModTime(mtime, mtime)

	fileStatFromInfoOs(fi, attrs)
}

// LStat implements [sftp.ServerHandler].
func (h *ServerHandler) LStat(_ context.Context, req *sshfx.LStatPacket) (*sshfx.Attributes, error) {
	if runtime.GOOS == "windows" && req.Path == "/" {
		return driveListAttrs(), nil
	}
	lpath, err := h.toLocalPath(req.Path)
	if err != nil {
		return nil, err
	}

	fi, err := os.Lstat(lpath)
	if err != nil {
		return nil, err
	}

	return fileInfoToAttrs(fi), nil
}

// Stat implements [sftp.ServerHandler].
func (h *ServerHandler) Stat(_ context.Context, req *sshfx.StatPacket) (*sshfx.Attributes, error) {
	if runtime.GOOS == "windows" && req.Path == "/" {
		return driveListAttrs(), nil
	}
	lpath, err := h.toLocalPath(req.Path)
	if err != nil {
		return nil, err
	}

	fi, err := os.Stat(lpath)
	if err != nil {
		return nil, err
	}

	return fileInfoToAttrs(fi), nil
}

func driveListAttrs() *sshfx.Attributes {
	attrs := new(sshfx.Attributes)
	attrs.SetPermissions(sshfx.ModeDir | 0555)
	return attrs
}

// ReadLink implements [sftp.ServerHandler].
func (h *ServerHandler) ReadLink(_ context.Context, req *sshfx.ReadLinkPacket) (string, error) {
	lpath, err := h.toLocalPath(req.Path)
	if err != nil {
		return "", err
	}

	return readLink(lpath)
}

// RealPath implements [sftp.ServerHandler].
func (h *ServerHandler) RealPath(_ context.Context, req *sshfx.RealPathPacket) (string, error) {
	return h.canonicalPath(req.Path)
}

// Open implements [sftp.ServerHandler].
func (h *ServerHandler) Open(_ context.Context, req *sshfx.OpenPacket) (sftp.FileHandler, error) {
	if h.ReadOnly {
		if req.PFlags&(sshfx.FlagWrite|sshfx.FlagCreate|sshfx.FlagTruncate) != 0 {
			return nil, sshfx.StatusPermissionDenied
		}
	}

	lpath, err := h.toLocalPath(req.Filename)
	if err != nil {
		return nil, err
	}

	var osFlags int

	switch {
	case req.PFlags&sshfx.FlagRead != 0:
		if req.PFlags&sshfx.FlagWrite != 0 {
			osFlags |= os.O_RDWR
		} else {
			osFlags |= os.O_RDONLY
		}

	case req.PFlags&sshfx.FlagWrite != 0:
		osFlags |= os.O_WRONLY

	default:
		return nil, fs.ErrInvalid
	}

	// Don't use O_APPEND flag as it conflicts with WriteAt.
	// The sshfx.FlagAppend is a no-op here as the client sends the offsets anyways.

	if req.PFlags&sshfx.FlagCreate != 0 {
		osFlags |= os.O_CREATE
	}
	if req.PFlags&sshfx.FlagTruncate != 0 {
		osFlags |= os.O_TRUNC
	}
	if req.PFlags&sshfx.FlagExclusive != 0 {
		osFlags |= os.O_EXCL
	}

	// Like OpenSSH, we only handle permissions here, and only when the file is being created.
	// Otherwise, the permissions are ignored.

	var perms sshfx.FileMode = 0666
	if req.Attrs.HasPermissions() {
		perms = req.Attrs.GetPermissions().ChmodPerm()
	}

	return h.openfile(lpath, osFlags, fs.FileMode(perms))
}

// OpenDir implements [sftp.ServerHandler].
func (h *ServerHandler) OpenDir(_ context.Context, req *sshfx.OpenDirPacket) (sftp.DirHandler, error) {
	lpath, err := h.toLocalPath(req.Path)
	if err != nil {
		return nil, err
	}

	d, err := h.openfile(lpath, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}

	attr, err := d.Stat()
	if err != nil {
		return nil, err
	}

	if !attr.GetPermissions().IsDir() {
		d.Close()
		return nil, fmt.Errorf("not a directory")
	}

	return d, nil
}
