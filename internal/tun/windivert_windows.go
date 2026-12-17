//go:build integration && windows && amd64

package tun

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"

	"github.com/jay-waves/sshore/internal/tun/packetqueue"
	"golang.org/x/sys/windows"
)

const divertBatchSize = 64
const divertMaxPacketSize = 40 + 0xffff

// divertPacket mirrors Packet in tunnel/divert_windows.cpp. The address is an opaque
// value, safe to copy for a reply even after the receive buffer is reused.
type divertPacket struct {
	address [10]uint64
	length  uint32
	rewrite uint32
}

var _ [88]byte = [unsafe.Sizeof(divertPacket{})]byte{}

type divertAPI struct {
	open, receive, send, shutdown, close        uintptr
	create, destroy, host, claim, pump, replies uintptr
}

// Filter replacements reuse the same DLL for the lifetime of the process.
var loadDivert = sync.OnceValues(func() (*divertAPI, error) {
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
	api := new(divertAPI)
	for name, slot := range map[string]*uintptr{
		"ssho_routes_create":       &api.create,
		"ssho_routes_destroy":      &api.destroy,
		"ssho_routes_host":         &api.host,
		"ssho_routes_claim":        &api.claim,
		"ssho_divert_pump_flows":    &api.pump,
		"ssho_divert_send_udp":      &api.replies,
		"ssho_divert_open":         &api.open,
		"ssho_divert_receive_batch": &api.receive,
		"ssho_divert_send":         &api.send,
		"ssho_divert_shutdown":     &api.shutdown,
		"ssho_divert_close":        &api.close,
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

type divertDriver struct {
	api      *divertAPI
	handle   uintptr
	priority int16
	once     sync.Once
	done     chan struct{}
}

func openDivert(filter string, priority int16) (*divertDriver, error) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return nil, fmt.Errorf("WinDivert requires administrator rights; run the account daemon elevated")
	}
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
	return &divertDriver{api: api, handle: h, priority: priority, done: make(chan struct{})}, nil
}

func (d *divertDriver) receive(data []byte, packets []divertPacket) (int, int, error) {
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

func (d *divertDriver) send(data []byte, packets []divertPacket) error {
	status, _, _ := syscall.SyscallN(d.api.send, d.handle,
		uintptr(unsafe.Pointer(unsafe.SliceData(data))), uintptr(len(data)),
		uintptr(unsafe.Pointer(unsafe.SliceData(packets))), uintptr(len(packets)))
	if status != 0 {
		return fmt.Errorf("send WinDivert batch: %w", syscall.Errno(status))
	}
	return nil
}

func (d *divertDriver) dispose() {
	d.once.Do(func() {
		// Drain queued packets before closing. On failure, close to wake the reader.
		ok, _, _ := syscall.SyscallN(d.api.shutdown, d.handle)
		if ok != 0 {
			<-d.done
		}
		syscall.SyscallN(d.api.close, d.handle)
		if ok == 0 {
			<-d.done
		}
	})
}

// Native Tuple is the UDP association key. Convert its destination to
// netip only when opening a new stream.
type divertTuple struct {
	src, dst     [4]byte
	sport, dport uint16
}

// Mirrors native Datagram. The receive buffer is borrowed for one iteration.
type divertDatagram struct {
	context divertPacket
	divertTuple
	offset, size, run uint32
}

var _ [112]byte = [unsafe.Sizeof(divertDatagram{})]byte{}

func (d *divertDriver) pump(routes uintptr, data []byte, udp *[divertBatchSize]divertDatagram) (uint32, error) {
	var n uint32
	code, _, _ := syscall.SyscallN(d.api.pump, d.handle, routes, uintptr(unsafe.Pointer(unsafe.SliceData(data))), uintptr(len(data)), uintptr(unsafe.Pointer(udp)), uintptr(unsafe.Pointer(&n)))
	if code != 0 {
		return 0, fmt.Errorf("forward WinDivert batch: %w", syscall.Errno(code))
	}
	return n, nil
}

func (d *divertDriver) replies(routes uintptr, lane uint32, batch []*packetqueue.Request[divertDatagram]) error {
	code, _, _ := syscall.SyscallN(d.api.replies, d.handle, routes, uintptr(lane), uintptr(unsafe.Pointer(&batch[0])), uintptr(len(batch)))
	if code != 0 {
		return fmt.Errorf("send WinDivert replies: %w", syscall.Errno(code))
	}
	return nil
}
