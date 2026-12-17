package linux

import (
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/ebitengine/purego"
	"github.com/jay-waves/sshore/internal/tun/packetqueue"
)

type route struct {
	cookie uint64
	ip     [4]byte
	port   uint16
}

// Matches Binding in tunnel/ebpf_linux.cpp. Keep the complete native identity
// through enqueue, reply validation and teardown.
type udpBinding struct {
	cookie    uint64
	ip, relay [4]byte
	port      uint16
}

type udpSessionKey struct {
	udpBinding
	peer  [4]byte
	sport uint16
}

type udpReply = packetqueue.Request[udpSessionKey]

var native struct {
	listenPair func(string, uint16, *[2]int32) int32
	open       func(string, uint16, *uintptr) int32
	close      func(uintptr)
	update     func(uintptr, *[4]byte, uint8, bool) int32
	resolve    func(uintptr, *[4]byte, uint16, *route) int32
	receiveUDP func(uintptr, *udpInput, uintptr, uintptr) int32
	routeUDP   func(uintptr, *udpInput, uintptr)
	sendUDP    func(uintptr, uintptr, **udpReply, uintptr) uintptr
	releaseUDP func(uintptr, *udpBinding)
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
	receive, err := purego.Dlsym(lib, "ssho_receive_batch")
	if err != nil {
		purego.Dlclose(lib)
		return err
	}
	purego.RegisterFunc(&native.receiveUDP, receive)
	purego.RegisterLibFunc(&native.listenPair, lib, "ssho_listen_pair")
	purego.RegisterLibFunc(&native.open, lib, "ssho_bpf_open")
	purego.RegisterLibFunc(&native.close, lib, "ssho_bpf_close")
	purego.RegisterLibFunc(&native.update, lib, "ssho_bpf_update")
	purego.RegisterLibFunc(&native.resolve, lib, "ssho_bpf_resolve")
	purego.RegisterLibFunc(&native.routeUDP, lib, "ssho_bpf_route_udp")
	purego.RegisterLibFunc(&native.sendUDP, lib, "ssho_bpf_send_udp")
	purego.RegisterLibFunc(&native.releaseUDP, lib, "ssho_bpf_release_udp")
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
