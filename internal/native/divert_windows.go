//go:build windows && amd64

package native

import (
	"fmt"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DivertPacket mirrors Packet in native/divert.cpp. The address is an opaque
// value, safe to copy for a reply even after the receive buffer is reused.
type DivertPacket struct {
	address [10]uint64
	Length  uint32
	Rewrite uint32
}

var _ [88]byte = [unsafe.Sizeof(DivertPacket{})]byte{}

type divertAPI struct {
	open, receive, send, shutdown, close uintptr
}

// Filter replacements reuse the same DLL for the lifetime of the process.
var loadDivert = sync.OnceValues(func() (*divertAPI, error) {
	dll, err := Load()
	if err != nil {
		return nil, err
	}
	api := new(divertAPI)
	for name, slot := range map[string]*uintptr{
		"SshoDivertOpen":     &api.open,
		"SshoDivertReceive":  &api.receive,
		"SshoDivertSend":     &api.send,
		"SshoDivertShutdown": &api.shutdown,
		"SshoDivertClose":    &api.close,
	} {
		proc, err := dll.FindProc(name)
		if err != nil {
			dll.Release()
			return nil, err
		}
		*slot = proc.Addr()
	}
	return api, nil
})

type Divert struct {
	api    *divertAPI
	handle uintptr
}

func OpenDivert(filter string, priority int16) (*Divert, error) {
	api, err := loadDivert()
	if err != nil {
		return nil, err
	}
	expr, err := windows.BytePtrFromString(filter)
	if err != nil {
		return nil, err
	}
	h, _, errno := syscall.SyscallN(api.open, uintptr(unsafe.Pointer(expr)), uintptr(priority))
	if h == 0 || h == uintptr(windows.InvalidHandle) {
		return nil, fmt.Errorf("open WinDivert filter %q (WinDivert64.sys must be beside ssho): %w", filter, errno)
	}
	return &Divert{api: api, handle: h}, nil
}

func (d *Divert) Receive(data []byte, packets []DivertPacket) (int, int, error) {
	var size, count uint32
	status, _, _ := syscall.SyscallN(d.api.receive, d.handle,
		uintptr(unsafe.Pointer(unsafe.SliceData(data))), uintptr(len(data)),
		uintptr(unsafe.Pointer(unsafe.SliceData(packets))), uintptr(len(packets)),
		uintptr(unsafe.Pointer(&size)), uintptr(unsafe.Pointer(&count)))
	if status != 0 {
		return 0, 0, fmt.Errorf("receive WinDivert batch: %w", syscall.Errno(status))
	}
	return int(size), int(count), nil
}

func (d *Divert) Send(data []byte, packets []DivertPacket) error {
	status, _, _ := syscall.SyscallN(d.api.send, d.handle,
		uintptr(unsafe.Pointer(unsafe.SliceData(data))), uintptr(len(data)),
		uintptr(unsafe.Pointer(unsafe.SliceData(packets))), uintptr(len(packets)))
	if status != 0 {
		return fmt.Errorf("send WinDivert batch: %w", syscall.Errno(status))
	}
	return nil
}

func (d *Divert) Shutdown() error {
	ok, _, err := syscall.SyscallN(d.api.shutdown, d.handle)
	if ok == 0 {
		return err
	}
	return nil
}

func (d *Divert) Close() {
	syscall.SyscallN(d.api.close, d.handle)
}
