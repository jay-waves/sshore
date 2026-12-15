package linux

import (
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/ebitengine/purego"
)

type route struct {
	cookie uint64
	ip     [4]byte
	port   uint16
}

type reply struct {
	expected route
	relay    [4]byte
	code     int32
}

var native struct {
	open    func(string, uint16, *uintptr) int32
	close   func(uintptr)
	update  func(uintptr, *[4]byte, uint8, bool) int32
	resolve func(uintptr, *[4]byte, uint16, *route) int32
	batch   func(uintptr, *route, uintptr)
	reply   func(uintptr, *reply, uintptr)
	release func(uintptr, uint64, *[4]byte)
}

var loadNative = sync.OnceValue(func() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	path := filepath.Join(filepath.Dir(exe), "ssho-native.so")
	if exe == "/usr/bin/ssho" {
		path = "/usr/lib/ssho/ssho-native.so"
	}
	lib, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return err
	}
	purego.RegisterLibFunc(&native.open, lib, "SshoBpfOpen")
	purego.RegisterLibFunc(&native.close, lib, "SshoBpfClose")
	purego.RegisterLibFunc(&native.update, lib, "SshoBpfUpdate")
	purego.RegisterLibFunc(&native.resolve, lib, "SshoBpfResolve")
	purego.RegisterLibFunc(&native.batch, lib, "SshoBpfResolveBatch")
	purego.RegisterLibFunc(&native.reply, lib, "SshoBpfCheckReplies")
	purego.RegisterLibFunc(&native.release, lib, "SshoBpfRelease")
	return nil
})

func (b *Backend) resolve(addr netip.Addr, port uint16) (netip.AddrPort, uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.handle == 0 {
		return netip.AddrPort{}, 0, net.ErrClosed
	}
	ip := addr.As4()
	var r route
	if code := native.resolve(b.handle, &ip, port, &r); code != 0 {
		return netip.AddrPort{}, 0, syscall.Errno(code)
	}
	return netip.AddrPortFrom(netip.AddrFrom4(r.ip), r.port), r.cookie, nil
}
