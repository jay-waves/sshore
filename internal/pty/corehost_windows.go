package pty

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CoreHost is the default backend. SSHO_USE_CONHOST=1 selects the inbox
// Windows ConPTY backend. SSHO_NATIVE_DLL can override the bundled DLL path.
type coreHostAPI struct {
	dll                              windows.DLL
	openProc, resizeProc, closeProc uintptr
}

func loadCoreHostAPI() (*coreHostAPI, error) {
	if os.Getenv("SSHO_USE_CONHOST") == "1" {
		return nil, nil
	}
	path := os.Getenv("SSHO_NATIVE_DLL")
	if path == "" {
		executable, err := os.Executable()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(filepath.Dir(executable), "ssho-native.dll")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.LoadLibraryEx(path, 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", path, err)
	}
	api := &coreHostAPI{dll: windows.DLL{Name: path, Handle: h}}
	for name, target := range map[string]*uintptr{
		"core_pty_open":   &api.openProc,
		"core_pty_resize": &api.resizeProc,
		"core_pty_close":  &api.closeProc,
	} {
		proc, findErr := api.dll.FindProc(name)
		if findErr != nil {
			api.dll.Release()
			return nil, findErr
		}
		*target = proc.Addr()
	}
	return api, nil
}

func coreHostResult(result uintptr) error {
	hr := uint32(result)
	if int32(hr) >= 0 {
		return nil
	}
	code := hr & 0xffff
	if code == 0 {
		return syscall.Errno(hr)
	}
	return syscall.Errno(code)
}

func (api *coreHostAPI) openSession(size windows.Coord, input, output windows.Handle, token *windows.Handle) error {
	result, _, _ := syscall.SyscallN(api.openProc,
		uintptr(uint32(uint16(size.X))|uint32(uint16(size.Y))<<16),
		uintptr(input), uintptr(output), uintptr(unsafe.Pointer(token)))
	return coreHostResult(result)
}

func (api *coreHostAPI) resize(token windows.Handle, size windows.Coord) error {
	result, _, _ := syscall.SyscallN(api.resizeProc, uintptr(token),
		uintptr(uint32(uint16(size.X))|uint32(uint16(size.Y))<<16))
	return coreHostResult(result)
}

func (api *coreHostAPI) close(token windows.Handle) error {
	result, _, _ := syscall.SyscallN(api.closeProc, uintptr(token))
	return coreHostResult(result)
}
