//go:build linux && libfuse && cgo

package sftp

/*
#cgo CXXFLAGS: -std=c++17
#cgo pkg-config: fuse3
#include "lowlevel.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"os/exec"
	"path"
	"runtime/cgo"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Keep small requests from retaining large transfer buffers. A request owns
// its slice until the synchronous fuse_reply_* call has returned.
var transferPools [32]sync.Pool

func transferBuffer(size int) (*sync.Pool, *[]byte) {
	class := bits.Len(uint(max(size, 4096) - 1))
	pool := &transferPools[class]
	if b, ok := pool.Get().(*[]byte); ok {
		*b = (*b)[:size]
		return pool, b
	}
	b := make([]byte, size, 1<<class)
	return pool, &b
}

type fuseMount struct {
	fs      *backendFS
	point   string
	done    chan struct{}
	pending sync.WaitGroup
	ttl     C.double

	// Serialize namespace changes with path resolution. Data IO uses handles only.
	namespace sync.RWMutex
	mu        sync.Mutex
	next      uint64
	state     *C.mount_state
	handles   map[uint64]*fileHandle
}

func mountFTP(f *backendFS, point *string) (nativeMount, error) {
	m := &fuseMount{fs: f, point: *point, done: make(chan struct{}), handles: make(map[uint64]*fileHandle)}
	if f.live == nil {
		m.ttl = 1
	}
	id := cgo.NewHandle(m)
	p := C.CString(*point)
	defer C.free(unsafe.Pointer(p))
	var ro C.int
	if f.readOnly {
		ro = 1
	}
	m.state = C.new_state(C.uintptr_t(id))
	s := C.start_session(m.state, p, ro)
	if s == nil {
		C.delete_state(m.state)
		id.Delete()
		return nil, fmt.Errorf("libfuse mount %s failed", *point)
	}
	go func() {
		C.fuse_session_loop(s)
		m.pending.Wait()
		C.fuse_session_unmount(s)
		C.fuse_session_destroy(s)
		C.delete_state(m.state)
		id.Delete()
		for _, f := range m.handles {
			f.Close()
		}
		close(m.done)
	}()
	return m, nil
}

func (m *fuseMount) Wait() { <-m.done }

func (m *fuseMount) Unmount() error {
	return exec.Command("fusermount3", "-u", "--", m.point).Run()
}

func (m *fuseMount) nodePath(ino C.fuse_ino_t) (string, error) {
	if ino == C.FUSE_ROOT_ID {
		return "", nil
	}
	p := C.node_path(m.state, ino)
	if p == nil {
		return "", syscall.ESTALE
	}
	defer C.free(unsafe.Pointer(p))
	return C.GoString(p), nil
}

func nameData(name string) *C.char { return (*C.char)(unsafe.Pointer(unsafe.StringData(name))) }

//export dispatchFuse
func dispatchFuse(id C.uintptr_t, r C.request) {
	m := cgo.Handle(id).Value().(*fuseMount)
	// Only the request token survives the callback. Copy borrowed arguments now.
	name, other := C.GoString(r.name), C.GoString(r.other)
	var pool *sync.Pool
	var buf *[]byte
	if r.op == C.READ || r.op == C.WRITE {
		pool, buf = transferBuffer(int(r.size))
	}
	if r.op == C.WRITE {
		copy(*buf, unsafe.Slice((*byte)(unsafe.Pointer(r.data)), int(r.size)))
	}
	r.name, r.other, r.data = nil, nil, nil
	m.pending.Add(1)
	go func() {
		defer m.pending.Done()
		var data []byte
		if buf != nil {
			defer pool.Put(buf)
			data = *buf
		}
		if err := m.serve(r, name, other, data); err != nil {
			C.fuse_reply_err(r.req, C.int(ftpErrno(err)))
		}
	}()
}

func attr(id uint64, i os.FileInfo) C.struct_stat {
	a := C.struct_stat{
		st_ino:     C.ino_t(id),
		st_mode:    C.mode_t(ftpMode(i)),
		st_uid:     C.uid_t(os.Getuid()),
		st_gid:     C.gid_t(os.Getgid()),
		st_nlink:   1,
		st_size:    C.off_t(i.Size()),
		st_blksize: 4096,
		st_blocks:  C.blkcnt_t((i.Size() + 511) / 512),
	}
	at := ftpAccessTime(i)
	a.st_atim = C.struct_timespec{tv_sec: C.time_t(at.Unix()), tv_nsec: C.long(at.Nanosecond())}
	a.st_mtim = C.struct_timespec{tv_sec: C.time_t(i.ModTime().Unix()), tv_nsec: C.long(i.ModTime().Nanosecond())}
	a.st_ctim = a.st_mtim
	return a
}

func (m *fuseMount) entry(parent C.fuse_ino_t, child string, i os.FileInfo) *C.struct_fuse_entry_param {
	id := C.remember(m.state, parent, nameData(child), C.size_t(len(child)))
	if id == 0 {
		return nil
	}
	return &C.struct_fuse_entry_param{ino: id, attr: attr(uint64(id), i), attr_timeout: m.ttl, entry_timeout: m.ttl}
}

func (m *fuseMount) opened(r C.request, h *fileHandle, e *C.struct_fuse_entry_param) {
	m.mu.Lock()
	m.next++
	id := m.next
	m.handles[id] = h
	m.mu.Unlock()
	var direct C.int
	if m.fs.live != nil {
		direct = 1
	}
	if C.opened(r.req, C.uint64_t(id), direct, e) != 0 {
		m.mu.Lock()
		delete(m.handles, id)
		m.mu.Unlock()
		h.Close()
		if e != nil {
			C.drop_lookup(m.state, e.ino, 1)
		}
	}
}

func (m *fuseMount) serve(r C.request, child, other string, data []byte) error {
	q := r.req
	if r.fh != 0 {
		m.mu.Lock()
		f := m.handles[uint64(r.fh)]
		if r.op == C.RELEASE {
			delete(m.handles, uint64(r.fh))
		}
		m.mu.Unlock()
		if f == nil {
			return syscall.EBADF
		}
		switch r.op {
		case C.READ:
			b := data
			n, err := f.ReadAt(b, int64(r.off))
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			C.fuse_reply_buf(q, (*C.char)(unsafe.Pointer(unsafe.SliceData(b))), C.size_t(n))
		case C.WRITE:
			n, err := f.WriteAt(data, int64(r.off))
			if err != nil {
				return err
			}
			C.fuse_reply_write(q, C.size_t(n))
		case C.SYNC:
			C.fuse_reply_err(q, C.int(ftpErrno(f.Sync())))
		case C.RELEASE:
			C.fuse_reply_err(q, C.int(ftpErrno(f.Close())))
		case C.ATTR, C.SETATTR:
			return m.attributes(r, f.path, f)
		default:
			return syscall.ENOSYS
		}
		return nil
	}
	switch r.op {
	case C.RENAME, C.UNLINK, C.RMDIR, C.CREATE, C.MKDIR:
		m.namespace.Lock()
		defer m.namespace.Unlock()
	default:
		m.namespace.RLock()
		defer m.namespace.RUnlock()
	}
	name, err := m.nodePath(r.ino)
	if err != nil {
		return err
	}
	if child != "" {
		name = path.Join(name, child)
	}
	p, err := m.fs.remotePath(name)
	if err != nil {
		return err
	}
	switch r.op {
	case C.ATTR, C.SETATTR:
		return m.attributes(r, p, nil)
	case C.LOOKUP, C.MKDIR:
		if r.op == C.MKDIR {
			if err := m.fs.mkdir(name, os.FileMode(r.mode)); err != nil {
				return err
			}
		}
		i, err := m.fs.lstat(p)
		if err != nil {
			return err
		}
		e := m.entry(r.ino, child, i)
		if e == nil {
			return syscall.ESTALE
		}
		if C.fuse_reply_entry(q, e) != 0 {
			C.drop_lookup(m.state, e.ino, 1)
		}
	case C.OPENDIR:
		d, err := m.fs.openDirectory(p)
		if err != nil {
			return err
		}
		openDirectory(q, d.entries)
	case C.OPEN, C.CREATE:
		flags := int(r.flags) &^ syscall.O_NOFOLLOW
		if r.op == C.CREATE {
			flags |= os.O_CREATE
		}
		f, err := m.fs.open(name, flags, os.FileMode(r.mode))
		if err != nil {
			return err
		}
		var e *C.struct_fuse_entry_param
		if r.op == C.CREATE {
			i, err := f.Stat()
			if err != nil {
				f.Close()
				return err
			}
			e = m.entry(r.ino, child, i)
			if e == nil {
				f.Close()
				return syscall.ESTALE
			}
		}
		m.opened(r, f, e)
	case C.RENAME:
		if r.flags != 0 {
			return syscall.ENOTSUP
		}
		dest, err := m.nodePath(r.dest)
		if err != nil {
			return err
		}
		to := path.Join(dest, other)
		if err := m.fs.rename(name, to); err != nil {
			return err
		}
		C.move_node(m.state, r.ino, nameData(child), C.size_t(len(child)), r.dest, nameData(other), C.size_t(len(other)))
		C.fuse_reply_err(q, 0)
		return nil
	case C.UNLINK, C.RMDIR:
		if r.op == C.UNLINK {
			err = m.fs.remove(name, removeFile)
		} else {
			err = m.fs.remove(name, removeDirectory)
		}
		if err != nil {
			return err
		}
		C.move_node(m.state, r.ino, nameData(child), C.size_t(len(child)), 0, nil, 0)
		C.fuse_reply_err(q, 0)
		return nil
	case C.LINK_TARGET:
		target, err := m.fs.readlink(name)
		if err != nil {
			return err
		}
		t := C.CString(target)
		defer C.free(unsafe.Pointer(t))
		C.fuse_reply_readlink(q, t)
	case C.SPACE:
		s, err := m.fs.cachedCapacity(p)
		if err != nil {
			return err
		}
		a := C.struct_statvfs{
			f_blocks:  C.fsblkcnt_t(s.Blocks),
			f_bfree:   C.fsblkcnt_t(s.BlocksFree),
			f_bavail:  C.fsblkcnt_t(s.BlocksAvail),
			f_files:   C.fsfilcnt_t(s.Files),
			f_ffree:   C.fsfilcnt_t(s.FilesFree),
			f_bsize:   C.ulong(s.BlockSize),
			f_frsize:  C.ulong(s.FragmentSize),
			f_namemax: C.ulong(s.MaxNameLength),
		}
		C.fuse_reply_statfs(q, &a)
	default:
		return syscall.ENOSYS
	}
	return nil
}

func (m *fuseMount) attributes(r C.request, p string, f *fileHandle) error {
	if r.op == C.SETATTR {
		if err := m.fs.writable(); err != nil {
			return err
		}
		mask := r.flags
		if mask&(C.FUSE_SET_ATTR_UID|C.FUSE_SET_ATTR_GID) != 0 {
			return syscall.ENOTSUP
		}
		var u ftpAttributeUpdate
		if mask&C.FUSE_SET_ATTR_SIZE != 0 {
			x := int64(r.attr.st_size)
			u.size = &x
		}
		if mask&C.FUSE_SET_ATTR_MODE != 0 {
			x := os.FileMode(r.attr.st_mode).Perm()
			u.mode = &x
		}
		if mask&C.FUSE_SET_ATTR_ATIME_NOW != 0 {
			x := time.Now()
			u.atime = &x
		} else if mask&C.FUSE_SET_ATTR_ATIME != 0 {
			x := time.Unix(int64(r.attr.st_atim.tv_sec), int64(r.attr.st_atim.tv_nsec))
			u.atime = &x
		}
		if mask&C.FUSE_SET_ATTR_MTIME_NOW != 0 {
			x := time.Now()
			u.mtime = &x
		} else if mask&C.FUSE_SET_ATTR_MTIME != 0 {
			x := time.Unix(int64(r.attr.st_mtim.tv_sec), int64(r.attr.st_mtim.tv_nsec))
			u.mtime = &x
		}
		if err := m.fs.setAttributes(p, f, u); err != nil {
			return err
		}
	}
	var i os.FileInfo
	var err error
	if f != nil {
		i, err = f.cachedStat()
	} else {
		i, err = m.fs.lstat(p)
	}
	if err != nil {
		return err
	}
	a := attr(uint64(r.ino), i)
	C.fuse_reply_attr(r.req, &a, m.ttl)
	return nil
}

// Offsets keep the snapshot pointer-free across the cgo boundary.
func openDirectory(q C.fuse_req_t, files []os.FileInfo) {
	entries := make([]C.directory_entry, len(files))
	total := 0
	for _, f := range files {
		total += len(f.Name()) + 1
	}
	names := make([]byte, 0, total)
	for j, f := range files {
		entries[j] = C.directory_entry{name_offset: C.size_t(len(names)), mode: C.mode_t(ftpMode(f))}
		names = append(names, f.Name()...)
		names = append(names, 0)
	}
	C.open_directory(q, unsafe.SliceData(entries), C.size_t(len(entries)), (*C.char)(unsafe.Pointer(unsafe.SliceData(names))), C.size_t(len(names)))
}
