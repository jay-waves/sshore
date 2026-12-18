package mnt

import (
	"context"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
	"github.com/pkg/sftp/v2/encoding/ssh/filexfer/openssh"
	"github.com/pkg/sftp/v2/localfs"
)

// ServeExport exposes one opened directory to a peer over the authenticated SFTP data stream.
func ServeExport(conn io.ReadWriteCloser, root *os.Root, readOnly, excludeMountTree bool) error {
	handler := &exportHandler{root: root, readOnly: readOnly, excludeMountTree: excludeMountTree}
	server := sftp.Server{
		Handler: handler, Debug: io.Discard, MaxDataLength: 64 << 10,
		ParallelReads: true, EnableOpenStat: true, EnableRealPathStat: true,
	}
	return server.Serve(conn)
}

type exportHandler struct {
	sftp.UnimplementedServerHandler
	root             *os.Root
	readOnly         bool
	excludeMountTree bool
	next             atomic.Uint64
}

func (h *exportHandler) path(name string) (string, error) {
	name = exportPath(name)
	if name == "" {
		return "", os.ErrPermission
	}
	if h.excludeMountTree {
		first, _, _ := strings.Cut(filepath.ToSlash(name), "/")
		if IsMountManagementName(first) {
			return "", os.ErrPermission
		}
	}
	return name, nil
}

func IsMountManagementName(name string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(name, "n") || strings.EqualFold(name, ".ssho")
	}
	return name == "n" || name == ".ssho"
}

// Keep wire paths relative to the grant, including on Windows.
func exportPath(name string) string {
	name = strings.TrimPrefix(name, "/")
	if name == "" || name == "." {
		return "."
	}
	for part := range strings.SplitSeq(name, "/") {
		if ValidateName(part) != nil {
			return ""
		}
	}
	return filepath.FromSlash(name)
}

func (h *exportHandler) RealPath(_ context.Context, req *sshfx.RealPathPacket) (string, error) {
	name, err := h.path(req.Path)
	if err != nil {
		return "", err
	}
	if _, err := h.root.Stat(name); err != nil {
		return "", err
	}
	return path.Join("/", filepath.ToSlash(name)), nil
}

func exportAttrs(info os.FileInfo, err error) (*sshfx.Attributes, error) {
	if err != nil {
		return nil, err
	}
	var attrs sshfx.Attributes
	seconds := uint32(info.ModTime().Unix())
	attrs.SetACModTime(seconds, seconds)
	attrs.SetSize(uint64(info.Size()))
	attrs.SetPermissions(sshfx.FromGoFileMode(info.Mode()))
	return &attrs, nil
}

func (h *exportHandler) Stat(_ context.Context, req *sshfx.StatPacket) (*sshfx.Attributes, error) {
	name, err := h.path(req.Path)
	if err != nil {
		return nil, err
	}
	return exportAttrs(h.root.Stat(name))
}

func (h *exportHandler) LStat(_ context.Context, req *sshfx.LStatPacket) (*sshfx.Attributes, error) {
	name, err := h.path(req.Path)
	if err != nil {
		return nil, err
	}
	return exportAttrs(h.root.Lstat(name))
}

type exportFile struct {
	*localfs.File
	handle   string
	readOnly bool
}

func (f *exportFile) Handle() string { return f.handle }

func (f *exportFile) SetStat(attrs *sshfx.Attributes) error {
	if f.readOnly {
		return os.ErrPermission
	}
	if attrs.HasACModTime() || attrs.HasUserGroup() || attrs.HasExtended() {
		return sshfx.StatusOpUnsupported
	}
	if attrs.HasSize() {
		if err := f.File.File.Truncate(int64(attrs.GetSize())); err != nil {
			return err
		}
	}
	if attrs.HasPermissions() {
		return f.File.File.Chmod(os.FileMode(attrs.GetPermissions().Perm()))
	}
	return nil
}

func (h *exportHandler) open(name string, flags int, mode os.FileMode) (*exportFile, error) {
	name, err := h.path(name)
	if err != nil {
		return nil, err
	}
	file, err := h.root.OpenFile(name, flags, mode)
	if err != nil {
		return nil, err
	}
	return &exportFile{File: &localfs.File{File: file}, handle: strconv.FormatUint(h.next.Add(1), 10), readOnly: h.readOnly}, nil
}

func (h *exportHandler) OpenDir(_ context.Context, req *sshfx.OpenDirPacket) (sftp.DirHandler, error) {
	name, err := h.path(req.Path)
	if err != nil {
		return nil, err
	}
	file, err := h.open(name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	return &exportDir{exportFile: file, hideManagement: h.excludeMountTree && name == "."}, nil
}

type exportDir struct {
	*exportFile
	hideManagement bool
}

func (d *exportDir) ReadDir(maxDataLen uint32) ([]*sshfx.NameEntry, error) {
	for {
		entries, err := d.exportFile.ReadDir(maxDataLen)
		if !d.hideManagement {
			return entries, err
		}
		filtered := entries[:0]
		for _, entry := range entries {
			if IsMountManagementName(entry.Filename) {
				continue
			}
			filtered = append(filtered, entry)
		}
		if err != nil || len(filtered) != 0 || len(entries) == 0 {
			return filtered, err
		}
	}
}

func (h *exportHandler) Open(_ context.Context, req *sshfx.OpenPacket) (sftp.FileHandler, error) {
	flags := req.PFlags
	if h.readOnly && flags != sshfx.FlagRead {
		return nil, os.ErrPermission
	}
	mode := os.O_RDONLY
	switch flags & (sshfx.FlagRead | sshfx.FlagWrite) {
	case sshfx.FlagRead | sshfx.FlagWrite:
		mode = os.O_RDWR
	case sshfx.FlagWrite:
		mode = os.O_WRONLY
	case sshfx.FlagRead:
		if flags != sshfx.FlagRead {
			return nil, os.ErrInvalid
		}
	default:
		return nil, os.ErrInvalid
	}
	if flags&sshfx.FlagCreate != 0 {
		mode |= os.O_CREATE
	}
	if flags&sshfx.FlagExclusive != 0 {
		mode |= os.O_EXCL
	}
	if flags&sshfx.FlagTruncate != 0 {
		mode |= os.O_TRUNC
	}
	perm := os.FileMode(0666)
	if req.Attrs.HasPermissions() {
		perm = os.FileMode(req.Attrs.GetPermissions().Perm())
	}
	return h.open(req.Filename, mode, perm)
}

func (h *exportHandler) SetStat(_ context.Context, req *sshfx.SetStatPacket) error {
	if h.readOnly {
		return os.ErrPermission
	}
	name, err := h.path(req.Path)
	if err != nil {
		return err
	}
	attrs := req.Attrs
	if attrs.HasUserGroup() || attrs.HasExtended() {
		return sshfx.StatusOpUnsupported
	}
	if attrs.HasSize() {
		file, err := h.root.OpenFile(name, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		defer file.Close()
		if err := file.Truncate(int64(attrs.GetSize())); err != nil {
			return err
		}
	}
	if attrs.HasPermissions() {
		if err := h.root.Chmod(name, os.FileMode(attrs.GetPermissions().Perm())); err != nil {
			return err
		}
	}
	if attrs.HasACModTime() {
		atime, mtime := attrs.GetACModTime()
		return h.root.Chtimes(name, time.Unix(int64(atime), 0), time.Unix(int64(mtime), 0))
	}
	return nil
}

func (h *exportHandler) ReadLink(_ context.Context, req *sshfx.ReadLinkPacket) (string, error) {
	name, err := h.path(req.Path)
	if err != nil {
		return "", err
	}
	target, err := h.root.Readlink(name)
	if filepath.IsAbs(target) || filepath.VolumeName(target) != "" {
		return "", os.ErrPermission
	}
	return filepath.ToSlash(target), err
}

func (h *exportHandler) Mkdir(_ context.Context, req *sshfx.MkdirPacket) error {
	if h.readOnly {
		return os.ErrPermission
	}
	perm := os.FileMode(0755)
	if req.Attrs.HasPermissions() {
		perm = os.FileMode(req.Attrs.GetPermissions().Perm())
	}
	name, err := h.path(req.Path)
	if err != nil {
		return err
	}
	return h.root.Mkdir(name, perm)
}

func (h *exportHandler) Remove(_ context.Context, req *sshfx.RemovePacket) error {
	if h.readOnly {
		return os.ErrPermission
	}
	name, err := h.path(req.Path)
	if err != nil {
		return err
	}
	return h.root.Remove(name)
}

func (h *exportHandler) Rmdir(ctx context.Context, req *sshfx.RmdirPacket) error {
	return h.Remove(ctx, &sshfx.RemovePacket{Path: req.Path})
}

func (h *exportHandler) Rename(_ context.Context, req *sshfx.RenamePacket) error {
	if h.readOnly {
		return os.ErrPermission
	}
	oldName, err := h.path(req.OldPath)
	if err != nil {
		return err
	}
	newName, err := h.path(req.NewPath)
	if err != nil {
		return err
	}
	return h.root.Rename(oldName, newName)
}

func (h *exportHandler) POSIXRename(ctx context.Context, req *openssh.POSIXRenameExtendedPacket) error {
	return h.Rename(ctx, &sshfx.RenamePacket{OldPath: req.OldPath, NewPath: req.NewPath})
}
