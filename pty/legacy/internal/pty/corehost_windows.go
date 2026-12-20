package pty

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// coreHostSession owns the DLL reference and opaque PTY token.
type coreHostSession struct {
	dll                    windows.DLL
	resizeProc, closeProc  uintptr
	token                  windows.Handle
}

func openCoreHostSession(size windows.Coord, input, output windows.Handle) (*coreHostSession, error) {
	path := os.Getenv("SSHO_NATIVE_DLL")
	if path == "" {
		executable, err := os.Executable()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(filepath.Dir(executable), "ssho-corepty.dll")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.LoadLibraryEx(path, 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", path, err)
	}
	s := &coreHostSession{dll: windows.DLL{Name: path, Handle: h}}
	open, err := s.dll.FindProc("core_pty_open")
	if err != nil {
		s.dll.Release()
		return nil, err
	}
	resize, err := s.dll.FindProc("core_pty_resize")
	if err != nil {
		s.dll.Release()
		return nil, err
	}
	close, err := s.dll.FindProc("core_pty_close")
	if err != nil {
		s.dll.Release()
		return nil, err
	}
	s.resizeProc, s.closeProc = resize.Addr(), close.Addr()
	result, _, _ := syscall.SyscallN(open.Addr(),
		uintptr(uint32(uint16(size.X))|uint32(uint16(size.Y))<<16), uintptr(input), uintptr(output),
		uintptr(unsafe.Pointer(&s.token)))
	if err := coreHostResult(result); err != nil {
		s.dll.Release()
		return nil, err
	}
	return s, nil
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

func (s *coreHostSession) nativeHandle() windows.Handle { return s.token }

func (s *coreHostSession) resize(size windows.Coord) error {
	if s.token == 0 {
		return os.ErrClosed
	}
	result, _, _ := syscall.SyscallN(s.resizeProc, uintptr(s.token),
		uintptr(uint32(uint16(size.X))|uint32(uint16(size.Y))<<16))
	return coreHostResult(result)
}

func (s *coreHostSession) close() error {
	if s.token == 0 {
		return nil
	}
	token := s.token
	s.token = 0
	result, _, _ := syscall.SyscallN(s.closeProc, uintptr(token))
	s.dll.Release()
	return coreHostResult(result)
}
