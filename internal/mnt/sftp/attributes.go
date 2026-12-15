package sftp

import (
	"context"
	"os"
	"syscall"
	"time"

	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
)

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
	if update == (ftpAttributeUpdate{}) {
		return nil
	}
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
	if update.size != nil && opened != nil && handle == nil {
		return syscall.EISDIR
	}
	// Preserve the post-truncate mtime when only atime was supplied.
	if update.size != nil && update.atime != nil && update.mtime == nil {
		if handle != nil {
			if err := handle.Truncate(*update.size); err != nil {
				return err
			}
		} else if err := f.client.Truncate(p, *update.size); err != nil {
			return err
		}
		update.size = nil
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
	var attrs sshfx.Attributes
	if update.size != nil {
		attrs.SetSize(uint64(*update.size))
	}
	if mode != nil {
		attrs.SetPermissions(sshfx.FromGoFileMode(*mode))
	}
	atime, mtime := update.atime, update.mtime
	hasTimes := atime != nil || mtime != nil
	// The export service accepts size and permissions on handles but may
	// reject handle timestamps. Keep the latter a separate operation.
	if handle != nil && (mode != nil || update.size != nil) {
		if err := handle.SetStat(context.Background(), &attrs); err != nil {
			return err
		}
	}
	if !hasTimes {
		if handle != nil || (mode == nil && update.size == nil) {
			return nil
		}
		return f.client.SetStat(context.Background(), p, &attrs)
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
	attrs.SetACModTime(uint32(atime.Unix()), uint32(mtime.Unix()))
	return f.client.SetStat(context.Background(), p, &attrs)
}
