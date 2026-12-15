package native

import (
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Operation and request mirror the synchronous ABI in native/mount.cpp.
type Operation uint32

const (
	opVolume Operation = iota
	opStat
	Open
	Create
	Close
	opRead
	opWrite
	opFlush
	GetInfo
	SetBasic
	opSetSize
	opCanDelete
	opRemove
	Rename
	List
)

type metadata struct {
	size, modified, index uint64
	attributes            uint32
}

type request struct {
	op                          Operation
	options, access, attributes uint32
	handle                      uintptr
	name                        *uint16
	buffer                      unsafe.Pointer
	offset, writeTime           uint64
	length, transferred         uint32
	info                        metadata
}

type FileSystem interface {
	OpenFile(name string, flags int, mode os.FileMode, metadataOnly bool) (File, error)
	Stat(string) (os.FileInfo, error)
	Mkdir(string, os.FileMode) error
	Remove(string) error
	Rename(string, string) error
	Volume() (total, free uint64, label string, err error)
	Observe(Operation) func()
}

type File interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
	Stat() (os.FileInfo, error)
	Sync() error
	Truncate(int64) error
	Readdir(int) ([]os.FileInfo, error)
}

// A backend that caches by path can follow renamed handles, including
// children of a renamed directory. The open file identity must not change.
type namedFile interface {
	Renamed(name string)
}

type attributeFile interface {
	SetBasicInfo(name string, attrs uint32, access, write uint64) (os.FileInfo, error)
}

type volume struct {
	fs  FileSystem
	api *mountAPI
	// Rename and delete exclude path users, but normal requests can run
	// concurrently. The registry lock never spans a network operation.
	names     sync.RWMutex
	mu        sync.Mutex
	nodes     map[string]*node
	handles   map[uintptr]*handle
	nextIndex uint64
}

// Handles to a replaced destination keep the old node and SFTP handle. An
// empty name prevents path operations from touching its replacement.
type node struct {
	name  string
	index uint64
	refs  int
	write sync.Mutex
}
type handle struct {
	mu                    sync.Mutex
	file                  File
	node                  *node
	directory, appendOnly bool
}

func status(err error) windows.NTStatus {
	if err == nil {
		return 0
	}
	if s, ok := err.(windows.NTStatus); ok {
		return s
	}
	switch err {
	case io.EOF:
		return windows.STATUS_END_OF_FILE
	case windows.ERROR_INVALID_NAME:
		return windows.STATUS_OBJECT_NAME_INVALID
	default:
		return windows.STATUS_IO_DEVICE_ERROR
	}
}

func describe(i os.FileInfo, index uint64) metadata {
	attrs := uint32(windows.FILE_ATTRIBUTE_NORMAL)
	if i.IsDir() {
		attrs = windows.FILE_ATTRIBUTE_DIRECTORY
	} else if i.Mode().Perm()&0200 == 0 {
		attrs = windows.FILE_ATTRIBUTE_READONLY
	}
	t := windows.NsecToFiletime(i.ModTime().UnixNano())
	return metadata{uint64(i.Size()), uint64(t.HighDateTime)<<32 | uint64(t.LowDateTime), index, attrs}
}

func (v *volume) serve(r *request) error {
	if done := v.fs.Observe(r.op); done != nil {
		defer done()
	}
	if r.op == opVolume {
		total, free, label, err := v.fs.Volume()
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
	if r.op == Rename || r.op == opRemove {
		v.names.Lock()
		defer v.names.Unlock()
	} else {
		v.names.RLock()
		defer v.names.RUnlock()
	}
	switch r.op {
	case opStat:
		i, err := v.fs.Stat(windows.UTF16PtrToString(r.name))
		if err == nil {
			r.info = describe(i, 0)
		}
		return err
	case Open, Create:
		return v.open(r)
	}
	v.mu.Lock()
	h := v.handles[r.handle]
	v.mu.Unlock()
	if h == nil {
		return windows.STATUS_INVALID_HANDLE
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.op == Close {
		v.mu.Lock()
		delete(v.handles, r.handle)
		h.node.refs--
		if h.node.refs == 0 && h.node.name != "" {
			delete(v.nodes, h.node.name)
		}
		v.mu.Unlock()
		if h.file != nil {
			err := h.file.Close()
			h.file = nil
			return err
		}
		return nil
	}
	if h.file == nil {
		return windows.STATUS_INVALID_HANDLE
	}
	switch r.op {
	case opRead:
		n, err := h.file.ReadAt(unsafe.Slice((*byte)(r.buffer), r.length), int64(r.offset))
		r.transferred = uint32(n)
		if n > 0 && errors.Is(err, io.EOF) {
			return nil
		}
		return err
	case List, opCanDelete:
		return v.directory(h, r)
	case Rename:
		return v.rename(h.node, windows.UTF16PtrToString(r.name), r.options != 0)
	case opRemove:
		if h.node.name == "" {
			return nil
		}
		_ = h.file.Close()
		h.file = nil
		if err := v.fs.Remove(h.node.name); err != nil {
			return err
		}
		delete(v.nodes, h.node.name)
		h.node.name = ""
		return nil
	}
	return h.update(r)
}

func (v *volume) open(r *request) error {
	name := windows.UTF16PtrToString(r.name)
	dir := r.options&windows.FILE_DIRECTORY_FILE != 0
	regular := r.options&windows.FILE_NON_DIRECTORY_FILE != 0
	const unsupported = windows.FILE_CREATE_TREE_CONNECTION | windows.FILE_NO_EA_KNOWLEDGE |
		windows.FILE_OPEN_BY_FILE_ID | windows.FILE_RESERVE_OPFILTER | windows.FILE_OPEN_REQUIRING_OPLOCK |
		windows.FILE_COMPLETE_IF_OPLOCKED | windows.FILE_WRITE_THROUGH
	if dir && regular || r.options&unsupported != 0 {
		return windows.STATUS_INVALID_PARAMETER
	}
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
	if r.op == Create {
		if dir {
			if err := v.fs.Mkdir(name, mode|0111); err != nil {
				return err
			}
		} else {
			flags |= os.O_CREATE | os.O_EXCL
		}
	}
	const access = windows.FILE_READ_ATTRIBUTES | windows.SYNCHRONIZE
	const options = windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT |
		windows.FILE_SYNCHRONOUS_IO_ALERT | windows.FILE_DIRECTORY_FILE | windows.FILE_NON_DIRECTORY_FILE
	metadataOnly := r.op == Open && r.options>>24 == windows.FILE_OPEN &&
		r.options&0xffffff&^uint32(options) == 0 && r.access&windows.FILE_READ_ATTRIBUTES != 0 && r.access&^uint32(access) == 0
	f, err := v.fs.OpenFile(name, flags, mode, metadataOnly)
	if !regular && r.op == Open && errors.Is(err, windows.STATUS_FILE_IS_A_DIRECTORY) {
		f, err = v.fs.OpenFile(name, os.O_RDONLY, 0, false)
		dir = true
	}
	if err != nil {
		return err
	}
	i, err := f.Stat()
	if err == nil {
		if dir && !i.IsDir() {
			err = windows.STATUS_NOT_A_DIRECTORY
		}
		if regular && i.IsDir() {
			err = windows.STATUS_FILE_IS_A_DIRECTORY
		}
	}
	if err != nil {
		_ = f.Close()
		return err
	}
	v.mu.Lock()
	n := v.nodes[name]
	if n == nil {
		v.nextIndex++
		n = &node{name: name, index: v.nextIndex}
		v.nodes[name] = n
	}
	n.refs++
	v.handles[r.handle] = &handle{file: f, node: n, directory: i.IsDir(), appendOnly: write == windows.FILE_APPEND_DATA}
	v.mu.Unlock()
	r.info = describe(i, n.index)
	return nil
}

func (h *handle) update(r *request) error {
	h.node.write.Lock()
	defer h.node.write.Unlock()
	var i os.FileInfo
	var err error
	switch r.op {
	case GetInfo:
	case opFlush:
		err = h.file.Sync()
	case SetBasic:
		if f, ok := h.file.(attributeFile); ok {
			i, err = f.SetBasicInfo(h.node.name, r.attributes, r.offset, r.writeTime)
		} else {
			return windows.STATUS_ACCESS_DENIED
		}
	case opSetSize:
		if r.options != 0 {
			i, err = h.file.Stat()
			if err != nil {
				return err
			}
			if uint64(i.Size()) > r.offset {
				i = nil
			}
		}
		if i == nil {
			err = h.file.Truncate(int64(r.offset))
		}
	case opWrite:
		appendMode, constrained := r.options&1 != 0, r.options&2 != 0
		if h.appendOnly && !appendMode {
			return windows.STATUS_ACCESS_DENIED
		}
		data := unsafe.Slice((*byte)(r.buffer), r.length)
		if appendMode || constrained {
			stat, e := h.file.Stat()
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
			n, err = h.file.WriteAt(data, int64(r.offset))
			r.transferred = uint32(n)
		}
	default:
		return windows.STATUS_INVALID_PARAMETER
	}
	if err != nil {
		return err
	}
	if i == nil {
		i, err = h.file.Stat()
	}
	if err == nil {
		r.info = describe(i, h.node.index)
	}
	return err
}

func (v *volume) rename(n *node, target string, replace bool) error {
	source := n.name
	if source == "" {
		return windows.STATUS_OBJECT_NAME_NOT_FOUND
	}
	if source == target {
		return nil
	}
	if !replace {
		_, err := v.fs.Stat(target)
		if err == nil {
			return windows.STATUS_OBJECT_NAME_COLLISION
		}
		if !errors.Is(err, windows.STATUS_OBJECT_NAME_NOT_FOUND) {
			return err
		}
	}
	if err := v.fs.Rename(source, target); err != nil {
		return err
	}
	if old := v.nodes[target]; old != nil {
		old.name = ""
		delete(v.nodes, target)
	}
	// The namespace lock excludes open, close and all other path users.
	// Update each shared node once and notify every handle on that node.
	for _, h := range v.handles {
		name := h.node.name
		if name == source || strings.HasPrefix(name, source+`\`) {
			delete(v.nodes, name)
			h.node.name = target + name[len(source):]
			v.nodes[h.node.name] = h.node
		}
		if h.node.name == target || strings.HasPrefix(h.node.name, target+`\`) {
			if file, ok := h.file.(namedFile); ok {
				file.Renamed(h.node.name)
			}
		}
	}
	return nil
}

func (v *volume) directory(h *handle, r *request) error {
	if r.op == opCanDelete && !h.directory {
		return nil
	}
	if h.node.name == "" {
		return windows.STATUS_OBJECT_NAME_NOT_FOUND
	}
	dir, err := v.fs.OpenFile(h.node.name, os.O_RDONLY, 0, false)
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.Readdir(-1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if r.op == opCanDelete {
		if len(entries) > 0 {
			return windows.STATUS_DIRECTORY_NOT_EMPTY
		}
		return nil
	}
	for _, entry := range entries {
		name, err := windows.UTF16FromString(entry.Name())
		if err != nil {
			return windows.STATUS_OBJECT_NAME_INVALID
		}
		info := describe(entry, 0)
		code, _, _ := syscall.SyscallN(v.api.addEntry, uintptr(r.buffer),
			uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)-1), uintptr(unsafe.Pointer(&info)))
		if code != 0 {
			return windows.NTStatus(code)
		}
	}
	return nil
}
