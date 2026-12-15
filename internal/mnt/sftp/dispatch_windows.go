package sftp

import (
	"errors"
	"io"
	"os"
	"sync"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"github.com/jay-waves/sshore/internal/mnt"
	"golang.org/x/sys/windows"
)

// fspOperation and request mirror the synchronous ABI in native/mount_windows.cpp.
type fspOperation uint32

const (
	opVolume fspOperation = iota
	opStat
	opOpen
	opCreate
	opClose
	opRead
	opWrite
	opFlush
	opGetInfo
	opSetBasic
	opSetSize
	opCanDelete
	opRemove
	opRename
	opList
)

type metadata struct {
	size, modified uint64
	attributes     uint32
}

type request struct {
	op                          fspOperation
	options, access, attributes uint32
	handle                      uintptr
	name                        *uint16
	buffer                      unsafe.Pointer
	offset, writeTime           uint64
	length, transferred         uint32
	info                        metadata
}

type volume struct {
	backend *backendFS
	pool    *ftpWindowsMetadataPool
	api     *mountAPI
	// WinFsp owns file contexts. Only Go objects live in the registry.
	handles sync.Map // uintptr -> *ftpWindowsFile
}

func describe(i os.FileInfo) metadata {
	attrs := uint32(windows.FILE_ATTRIBUTE_NORMAL)
	if i.IsDir() {
		attrs = windows.FILE_ATTRIBUTE_DIRECTORY
	} else if i.Mode().Perm()&0200 == 0 {
		attrs = windows.FILE_ATTRIBUTE_READONLY
	}
	t := windows.NsecToFiletime(i.ModTime().UnixNano())
	return metadata{uint64(i.Size()), uint64(t.HighDateTime)<<32 | uint64(t.LowDateTime), attrs}
}

func (v *volume) serve(r *request) error {
	if done := v.Observe(r.op); done != nil {
		defer done()
	}
	if r.op == opVolume {
		total, free, label, err := v.Volume()
		if err != nil {
			return err
		}
		reply := (*struct {
			total, free uint64
			label       [32]uint16
		})(r.buffer)
		reply.total, reply.free = total, free
		dst := reply.label[:]
		n := copy(dst, utf16.Encode([]rune(label)))
		if n > 0 && dst[n-1] >= 0xd800 && dst[n-1] <= 0xdbff {
			n--
		}
		r.transferred = uint32(n)
		return nil
	}
	switch r.op {
	case opStat:
		i, err := v.Stat(windows.UTF16PtrToString(r.name))
		if err == nil {
			r.info = describe(i)
		}
		return err
	case opOpen, opCreate:
		return v.open(r)
	}
	var value any
	if r.op == opClose || r.op == opRemove {
		value, _ = v.handles.LoadAndDelete(r.handle)
	} else {
		value, _ = v.handles.Load(r.handle)
	}
	if value == nil {
		if r.op == opClose {
			return nil
		}
		return windows.STATUS_INVALID_HANDLE
	}
	f := value.(*ftpWindowsFile)
	switch r.op {
	case opClose:
		return v.closeFile(f)
	case opRead:
		if f.mirror != nil {
			return windows.STATUS_FILE_IS_A_DIRECTORY
		}
		if f.lease != nil {
			return windows.STATUS_ACCESS_DENIED
		}
		n, err := f.ReadAt(unsafe.Slice((*byte)(r.buffer), r.length), int64(r.offset))
		r.transferred = uint32(n)
		if n > 0 && errors.Is(err, io.EOF) {
			return nil
		}
		return err
	case opList, opCanDelete:
		if r.op == opCanDelete && !f.directory {
			return nil
		}
		return v.directory(r)
	case opRename:
		source := windows.UTF16PtrToString((*uint16)(r.buffer))
		target := windows.UTF16PtrToString(r.name)
		if source == target {
			return nil
		}
		if r.options == 0 {
			_, err := v.Stat(target)
			if err == nil {
				return windows.STATUS_OBJECT_NAME_COLLISION
			}
			if ftpWindowsError(err) != windows.STATUS_OBJECT_NAME_NOT_FOUND {
				return err
			}
		}
		return v.Rename(source, target)
	case opRemove:
		_ = v.closeFile(f)
		return v.Remove(windows.UTF16PtrToString((*uint16)(r.buffer)))
	}
	return f.update(r)
}

func (v *volume) open(r *request) error {
	name := windows.UTF16PtrToString(r.name)
	dir := r.options&windows.FILE_DIRECTORY_FILE != 0
	regular := r.options&windows.FILE_NON_DIRECTORY_FILE != 0
	flags := os.O_RDONLY
	write := r.access & (windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA)
	if !dir && write != 0 {
		flags = os.O_WRONLY
		if r.access&windows.FILE_READ_DATA != 0 {
			flags = os.O_RDWR
		}
	}
	mode := os.FileMode(0666)
	if r.attributes&windows.FILE_ATTRIBUTE_READONLY != 0 {
		mode = 0444
	}
	if r.op == opCreate {
		if dir {
			if err := v.Mkdir(name, mode|0111); err != nil {
				return err
			}
		} else {
			flags |= os.O_CREATE | os.O_EXCL
		}
	}
	const access = windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE
	const options = windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT |
		windows.FILE_SYNCHRONOUS_IO_ALERT | windows.FILE_DIRECTORY_FILE | windows.FILE_NON_DIRECTORY_FILE
	metadataOnly := r.op == opOpen && r.options>>24 == windows.FILE_OPEN &&
		r.options&0xffffff&^uint32(options) == 0 && r.access&windows.FILE_READ_ATTRIBUTES != 0 && r.access&^uint32(access) == 0
	f, err := v.OpenFile(name, flags, mode, metadataOnly)
	if !regular && r.op == opOpen && ftpWindowsError(err) == windows.STATUS_FILE_IS_A_DIRECTORY {
		f, err = v.OpenFile(name, os.O_RDONLY, 0, false)
		dir = true
	}
	if err != nil {
		return err
	}
	i, err := f.stat()
	if err == nil {
		if dir && !i.IsDir() {
			err = windows.STATUS_NOT_A_DIRECTORY
		}
		if regular && i.IsDir() {
			err = windows.STATUS_FILE_IS_A_DIRECTORY
		}
	}
	if err != nil {
		_ = v.closeFile(f)
		return err
	}
	f.directory = i.IsDir()
	f.appendOnly = write == windows.FILE_APPEND_DATA
	v.handles.Store(r.handle, f)
	r.info = describe(i)
	return nil
}

func (f *ftpWindowsFile) update(r *request) error {
	if f.lease != nil || f.mirror != nil {
		if r.op != opGetInfo && r.op != opFlush {
			return windows.STATUS_ACCESS_DENIED
		}
	} else if r.name != nil {
		// A detached file still has its original SFTP handle, but no usable path.
		if *r.name == 0 {
			if f.handle == nil {
				return windows.STATUS_INVALID_HANDLE
			}
		} else {
			local, err := f.fs.mutablePath(windows.UTF16PtrToString(r.name))
			if err != nil {
				return err
			}
			p, err := f.fs.remotePath(local)
			if err != nil {
				return err
			}
			f.path = p
		}
	}
	var i os.FileInfo
	var err error
	switch r.op {
	case opGetInfo:
	case opFlush:
		if f.lease == nil && f.mirror == nil {
			err = f.Sync()
		}
	case opSetBasic:
		i, err = f.setBasicInfo(r.attributes, r.offset, r.writeTime)
	case opSetSize:
		if r.options != 0 {
			i, err = f.stat()
			if err != nil {
				return err
			}
			if uint64(i.Size()) > r.offset {
				i = nil
			}
		}
		if i == nil {
			err = f.Truncate(int64(r.offset))
		}
	case opWrite:
		appendMode, constrained := r.options&1 != 0, r.options&2 != 0
		if f.appendOnly && !appendMode {
			return windows.STATUS_ACCESS_DENIED
		}
		data := unsafe.Slice((*byte)(r.buffer), r.length)
		if appendMode || constrained {
			stat, e := f.stat()
			if e != nil {
				return e
			}
			end := uint64(stat.Size())
			if appendMode {
				r.offset = end
			}
			if constrained {
				if r.offset >= end {
					data = nil
				} else if limit := end - r.offset; limit < uint64(len(data)) {
					data = data[:limit]
				}
			}
		}
		if len(data) > 0 {
			var n int
			n, err = f.WriteAt(data, int64(r.offset))
			r.transferred = uint32(n)
		}
	default:
		return windows.STATUS_INVALID_PARAMETER
	}
	if err != nil {
		return err
	}
	if i == nil {
		i, err = f.stat()
	}
	if err == nil {
		r.info = describe(i)
	}
	return err
}

type directoryEntry struct {
	info           metadata
	offset, length uint32
}

// The DLL consumes each bounded batch synchronously. Neither slice contains Go pointers.
func (v *volume) directory(r *request) error {
	name := windows.UTF16PtrToString(r.name)
	if name == "" {
		return windows.STATUS_OBJECT_NAME_NOT_FOUND
	}
	local, mirror, err := v.backend.volumePath(name)
	if err != nil {
		return err
	}
	var entries []os.FileInfo
	if mirror != nil {
		entries = []os.FileInfo{mirror.child}
	} else {
		p, err := v.backend.remotePath(local)
		if err != nil {
			return err
		}
		entries, err = v.backend.readDirectory(p)
		if err != nil {
			return err
		}
	}
	if r.op == opCanDelete {
		if len(entries) > 0 {
			return windows.STATUS_DIRECTORY_NOT_EMPTY
		}
		return nil
	}
	const batch = 256
	items := make([]directoryEntry, 0, min(len(entries), batch))
	names := make([]uint16, 0, cap(items)*32)
	for len(entries) > 0 {
		n := min(batch, len(entries))
		items, names = items[:0], names[:0]
		for _, entry := range entries[:n] {
			name := entry.Name()
			if err := mnt.ValidateName(name); err != nil {
				return windows.ERROR_INVALID_NAME
			}
			start := len(names)
			for _, ch := range name {
				names = utf16.AppendRune(names, ch)
			}
			items = append(items, directoryEntry{describe(entry), uint32(start), uint32(len(names) - start)})
		}
		code, _, _ := syscall.SyscallN(v.api.addEntries, uintptr(r.buffer), uintptr(unsafe.Pointer(unsafe.SliceData(items))), uintptr(n), uintptr(unsafe.Pointer(unsafe.SliceData(names))), uintptr(len(names)))
		if code != 0 {
			return windows.NTStatus(code)
		}
		entries = entries[n:]
	}
	return nil
}
