package pty

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CoreHost is the default backend. SSHO_USE_CONHOST=1 selects the inbox
// Windows ConPTY backend. SSHO_COREHOST_DLL can override the bundled DLL path.
type coreHostAPI struct {
	dll    *windows.LazyDLL
	openProc   *windows.LazyProc
	resizeProc *windows.LazyProc
	closeProc  *windows.LazyProc
}

func loadCoreHostAPI() (*coreHostAPI, error) {
	if os.Getenv("SSHO_USE_CONHOST") == "1" {
		return nil, nil
	}
	path := os.Getenv("SSHO_COREHOST_DLL")
	if path == "" {
		executable, err := os.Executable()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(filepath.Dir(executable), "ssho_corepty.dll")
	}
	api := &coreHostAPI{dll: windows.NewLazyDLL(path)}
	api.openProc = api.dll.NewProc("CorePtyOpen")
	api.resizeProc = api.dll.NewProc("CorePtyResize")
	api.closeProc = api.dll.NewProc("CorePtyClose")
	if err := api.dll.Load(); err != nil {
		return nil, err
	}
	for _, proc := range []*windows.LazyProc{api.openProc, api.resizeProc, api.closeProc} {
		if err := proc.Find(); err != nil {
			return nil, err
		}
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
	result, _, _ := api.openProc.Call(
		uintptr(uint32(uint16(size.X))|uint32(uint16(size.Y))<<16),
		uintptr(input), uintptr(output), uintptr(unsafe.Pointer(token)),
	)
	return coreHostResult(result)
}

func (api *coreHostAPI) resize(token windows.Handle, size windows.Coord) error {
	result, _, _ := api.resizeProc.Call(uintptr(token),
		uintptr(uint32(uint16(size.X))|uint32(uint16(size.Y))<<16))
	return coreHostResult(result)
}

func (api *coreHostAPI) close(token windows.Handle) error {
	result, _, _ := api.closeProc.Call(uintptr(token))
	return coreHostResult(result)
}
