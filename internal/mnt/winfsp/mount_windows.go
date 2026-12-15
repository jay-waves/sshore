package winfsp

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type mountAPI struct {
	mount, unmount, addEntry uintptr
}

var loadMount = sync.OnceValues(func() (*mountAPI, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(filepath.Dir(exe), "ssho-native.dll")
	h, err := windows.LoadLibraryEx(path, 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", path, err)
	}
	dll := windows.DLL{Name: path, Handle: h}
	var api mountAPI
	var check uintptr
	for name, slot := range map[string]*uintptr{
		"SshoFspMount":    &api.mount,
		"SshoFspUnmount":  &api.unmount,
		"SshoFspAddEntry": &api.addEntry,
		"SshoFspCheck":    &check,
	} {
		proc, err := dll.FindProc(name)
		if err != nil {
			dll.Release()
			return nil, err
		}
		*slot = proc.Addr()
	}
	if ok, _, _ := syscall.SyscallN(check, unsafe.Sizeof(request{})); ok == 0 {
		dll.Release()
		return nil, fmt.Errorf("incompatible ssho-native.dll or missing ssho.sxs")
	}
	return &api, nil
})

func CheckMount() error {
	_, err := loadMount()
	return err
}

var (
	volumes    sync.Map
	nextVolume atomic.Uintptr
	dispatch   = syscall.NewCallback(func(id uintptr, r *request) uintptr {
		v, ok := volumes.Load(id)
		if !ok {
			return uintptr(windows.STATUS_DEVICE_OFF_LINE)
		}
		return uintptr(status(v.(*volume).serve(r)))
	})
)

// Mount registers one backend until all native dispatcher threads and Close
// callbacks have returned. Native storage never retains Go pointers.
func Mount(path *string, readOnly bool, fs FileSystem) (func(), error) {
	api, err := loadMount()
	if err != nil {
		return nil, err
	}
	point, err := windows.UTF16PtrFromString(*path)
	if err != nil {
		return nil, err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("identify Windows mount owner: %w", err)
	}
	group, err := windows.GetCurrentProcessToken().GetTokenPrimaryGroup()
	if err != nil {
		return nil, fmt.Errorf("identify Windows mount group: %w", err)
	}
	sid := user.User.Sid.String()
	sddl := "O:" + sid + "G:" + group.PrimaryGroup.String() + "D:P(A;;FA;;;" + sid + ")(A;;FA;;;SY)"
	security, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, fmt.Errorf("create Windows mount permissions: %w", err)
	}
	var ro uintptr
	if readOnly {
		ro = 1
	}
	id := nextVolume.Add(1)
	volumes.Store(id, &volume{fs: fs, api: api, nodes: make(map[string]*node), handles: make(map[uintptr]*handle)})
	var h uintptr
	code, _, _ := syscall.SyscallN(api.mount, uintptr(unsafe.Pointer(point)), ro,
		uintptr(unsafe.Pointer(security)), id, dispatch, uintptr(unsafe.Pointer(&h)))
	if code != 0 {
		volumes.Delete(id)
		return nil, windows.NTStatus(code)
	}
	if *path == "*:" {
		// SshoFspMount writes the assigned letter back into the UTF-16 buffer.
		*path = windows.UTF16PtrToString(point)
	}
	return func() {
		syscall.SyscallN(api.unmount, h)
		volumes.Delete(id)
	}, nil
}
