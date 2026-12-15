package native

import (
	"sync"
	"syscall"
	"unsafe"

	"github.com/winfsp/go-winfsp"
	"golang.org/x/sys/windows"
)

type mountAPI struct {
	mount, unmount uintptr
}

var loadMount = sync.OnceValues(func() (*mountAPI, error) {
	dll, err := Load()
	if err != nil {
		return nil, err
	}
	mount, err := dll.FindProc("SshoFspMount")
	if err != nil {
		dll.Release()
		return nil, err
	}
	unmount, err := dll.FindProc("SshoFspUnmount")
	if err != nil {
		dll.Release()
		return nil, err
	}
	// Directory buffers and Go callback delegates use the same DLL for the
	// lifetime of the process, including across dispatcher restarts.
	err = winfsp.LoadWinFSPWithDLL(&syscall.DLL{Name: dll.Name, Handle: syscall.Handle(dll.Handle)})
	if err != nil {
		return nil, err
	}
	return &mountAPI{mount.Addr(), unmount.Addr()}, nil
})

func CheckMount() error {
	_, err := loadMount()
	return err
}

// Mount starts the native dispatcher. Call the returned function exactly once
// before releasing any backend resources used by callbacks.
func Mount(path string, readOnly bool, fs winfsp.BehaviourBase) (func(), error) {
	api, err := loadMount()
	if err != nil {
		return nil, err
	}
	point, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	var ro uintptr
	if readOnly {
		ro = 1
	}
	callbacks, id, release := winfsp.RegisterCallbacks(fs)
	var handle uintptr
	status, _, _ := syscall.SyscallN(api.mount, uintptr(unsafe.Pointer(point)), ro,
		uintptr(unsafe.Pointer(callbacks)), unsafe.Sizeof(*callbacks), id,
		uintptr(unsafe.Pointer(&handle)))
	if status != 0 {
		release()
		return nil, windows.NTStatus(status)
	}
	return func() {
		syscall.SyscallN(api.unmount, handle)
		release()
	}, nil
}
