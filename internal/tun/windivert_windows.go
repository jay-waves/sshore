//go:build windows && amd64

package tun

import (
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const windivertLayerNetwork = 0

const divertBatchSize = 64
const divertMaxPacketSize = 40 + 0xffff

type divertAddress struct {
	Timestamp int64
	Flags     uint32
	Reserved  uint32
	Data      [64]byte
}

var _ [80 - unsafe.Sizeof(divertAddress{})]byte
var _ [unsafe.Sizeof(divertAddress{}) - 80]byte

type divertDriver struct {
	priority                                            int16
	dll                                                 *windows.DLL
	handle                                              uintptr
	recvEx, sendEx, send, checksum, shutdown, closeProc *windows.Proc
	once                                                sync.Once
	done                                                chan struct{}
}

func openDivert(filter string, priority int16) (*divertDriver, error) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return nil, fmt.Errorf("WinDivert requires administrator rights; run the account daemon elevated")
	}
	path := make([]uint16, 32768)
	n, err := windows.GetModuleFileName(0, &path[0], uint32(len(path)))
	if err != nil {
		return nil, fmt.Errorf("locate WinDivert runtime: %w", err)
	}
	dir := filepath.Dir(windows.UTF16ToString(path[:n]))
	h, err := windows.LoadLibraryEx(filepath.Join(dir, "WinDivert.dll"), 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return nil, fmt.Errorf("load WinDivert.dll beside ssho: %w", err)
	}
	dll := &windows.DLL{Name: "WinDivert.dll", Handle: h}
	d := &divertDriver{dll: dll, priority: priority, done: make(chan struct{})}
	for name, slot := range map[string]**windows.Proc{
		"WinDivertRecvEx": &d.recvEx, "WinDivertSendEx": &d.sendEx, "WinDivertSend": &d.send,
		"WinDivertHelperCalcChecksums": &d.checksum, "WinDivertShutdown": &d.shutdown,
		"WinDivertClose": &d.closeProc,
	} {
		p, e := dll.FindProc(name)
		if e != nil {
			dll.Release()
			return nil, e
		}
		*slot = p
	}
	open, err := dll.FindProc("WinDivertOpen")
	if err != nil {
		dll.Release()
		return nil, err
	}
	expr, err := windows.BytePtrFromString(filter)
	if err != nil {
		dll.Release()
		return nil, err
	}
	handle, _, callErr := open.Call(uintptr(unsafe.Pointer(expr)), windivertLayerNetwork, uintptr(int64(priority)), 0)
	if handle == ^uintptr(0) {
		dll.Release()
		return nil, fmt.Errorf("open WinDivert filter %q (WinDivert64.sys must be beside ssho): %w", filter, callErr)
	}
	d.handle = handle
	return d, nil
}

func (d *divertDriver) receiveBatch(packets []byte, addresses []divertAddress) (int, int, error) {
	if len(packets) == 0 || len(addresses) == 0 {
		return 0, 0, fmt.Errorf("empty WinDivert receive batch")
	}
	var packetBytes uint32
	addressBytes := uint32(len(addresses)) * uint32(unsafe.Sizeof(divertAddress{}))
	r, _, err := d.recvEx.Call(
		d.handle,
		uintptr(unsafe.Pointer(&packets[0])), uintptr(len(packets)), uintptr(unsafe.Pointer(&packetBytes)),
		0, uintptr(unsafe.Pointer(&addresses[0])), uintptr(unsafe.Pointer(&addressBytes)), 0,
	)
	runtime.KeepAlive(packets)
	runtime.KeepAlive(addresses)
	if r == 0 {
		return 0, 0, err
	}
	addressSize := uint32(unsafe.Sizeof(divertAddress{}))
	if packetBytes > uint32(len(packets)) || addressBytes%addressSize != 0 || addressBytes/addressSize > uint32(len(addresses)) {
		return 0, 0, fmt.Errorf("invalid WinDivert receive batch sizes: packets=%d addresses=%d", packetBytes, addressBytes)
	}
	return int(packetBytes), int(addressBytes / addressSize), nil
}

func (d *divertDriver) inject(b []byte, addr *divertAddress, modified bool) error {
	if modified {
		addr.Flags &^= divertOutbound
		if err := d.calculateChecksums(b, addr); err != nil {
			return err
		}
	}
	var n uint32
	r, _, err := d.send.Call(d.handle, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(addr)))
	if r == 0 {
		return err
	}
	if int(n) != len(b) {
		return fmt.Errorf("partial WinDivert packet injection")
	}
	return nil
}

func (d *divertDriver) injectBatch(packets []byte, addresses []divertAddress) error {
	if len(packets) == 0 || len(addresses) == 0 {
		return nil
	}
	var n uint32
	r, _, err := d.sendEx.Call(
		d.handle, uintptr(unsafe.Pointer(&packets[0])), uintptr(len(packets)), uintptr(unsafe.Pointer(&n)),
		0, uintptr(unsafe.Pointer(&addresses[0])), uintptr(len(addresses))*unsafe.Sizeof(divertAddress{}), 0,
	)
	runtime.KeepAlive(packets)
	runtime.KeepAlive(addresses)
	if r == 0 {
		return err
	}
	if int(n) != len(packets) {
		return fmt.Errorf("partial WinDivert packet batch injection: %d of %d bytes", n, len(packets))
	}
	return nil
}

func (d *divertDriver) calculateChecksums(b []byte, addr *divertAddress) error {
	r, _, err := d.checksum.Call(uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(unsafe.Pointer(addr)), 0)
	if r == 0 {
		return fmt.Errorf("calculate WinDivert packet checksums: %w", err)
	}
	return nil
}

func (d *divertDriver) stop() {
	d.once.Do(func() {
		_, _, _ = d.shutdown.Call(d.handle, 1)
		_, _, _ = d.closeProc.Call(d.handle)
	})
}

func (d *divertDriver) dispose() {
	d.stop()
	<-d.done
	d.dll.Release()
}

func (d *divertDriver) discard() {
	d.stop()
	d.dll.Release()
}
