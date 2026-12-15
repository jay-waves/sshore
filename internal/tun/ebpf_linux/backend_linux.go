//go:build linux

package linux

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"syscall"
)

type Packet struct {
	Dst     netip.AddrPort
	Payload []byte
}

func (p Packet) Validate() error {
	if !p.Dst.IsValid() || p.Dst.Port() == 0 || p.Dst.Addr().Zone() != "" {
		return errors.New("invalid UDP destination")
	}
	// The 16-bit datagram length includes the eight-byte UDP header.
	if len(p.Payload) > 65535-8 {
		return errors.New("UDP payload too large")
	}
	return nil
}

type PacketPort interface {
	ReadPacket(context.Context) (Packet, error)
	WritePacket(context.Context, Packet) error
	Close() error
}

type Flow struct {
	Proto   uint8
	OrigDst netip.AddrPort
	Conn    net.Conn
	Packets PacketPort
}

type Backend struct {
	CgroupPath       string
	LowLatency       func(netip.Addr) bool
	NetworkNamespace string
	Address          string

	mu        sync.Mutex
	cancel    context.CancelFunc
	listeners []net.Listener
	udp       []*net.UDPConn
	handle    uintptr
	flows     chan Flow
	wg        sync.WaitGroup
	sessions  map[udpSessionKey]*packetPort
}

func (b *Backend) Start(ctx context.Context) (<-chan Flow, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cancel != nil {
		return nil, errors.New("linux backend already started")
	}
	if b.CgroupPath == "" {
		return nil, errors.New("linux backend requires a cgroup v2 path")
	}
	if err := loadNative(); err != nil {
		return nil, err
	}
	port, listeners, udp, err := listenSockets(b.Address, b.NetworkNamespace)
	if err != nil {
		return nil, err
	}
	if code := native.open(b.CgroupPath, port, &b.handle); code != 0 {
		for _, ln := range listeners {
			_ = ln.Close()
		}
		for _, c := range udp {
			_ = c.Close()
		}
		return nil, syscall.Errno(code)
	}
	ctx, b.cancel = context.WithCancel(ctx)
	b.listeners = listeners
	b.udp = udp
	b.flows = make(chan Flow)
	b.sessions = make(map[udpSessionKey]*packetPort)
	for _, ln := range listeners {
		b.wg.Add(1)
		go b.accept(ctx, ln)
	}
	b.wg.Add(1)
	go b.readPackets4(ctx, udp[0])
	flows := b.flows
	go func() {
		b.wg.Wait()
		close(flows)
	}()
	go func() { <-ctx.Done(); b.closeResources() }()
	return b.flows, nil
}

const (
	DestinationTCP uint8 = 1 << iota
	DestinationUDP
)

func (b *Backend) UpdateDestination(addr netip.Addr, protocol uint8, enabled bool) error {
	if !addr.Is4() || !netip.MustParsePrefix("127.9.0.0/16").Contains(addr) {
		return errors.New("Linux eBPF imports require a virtual destination")
	}
	if protocol == 0 || protocol&^(DestinationTCP|DestinationUDP) != 0 {
		return fmt.Errorf("invalid Linux eBPF destination protocol mask %d", protocol)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.handle == 0 {
		return net.ErrClosed
	}
	ip := addr.As4()
	if code := native.update(b.handle, &ip, protocol, enabled); code != 0 {
		return syscall.Errno(code)
	}
	return nil
}

func (b *Backend) Close() error {
	b.closeResources()
	b.wg.Wait()
	return nil
}
func (b *Backend) closeResources() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cancel != nil {
		b.cancel()
	}
	// Stop new kernel redirection before closing its userspace endpoints. This
	// avoids a teardown window in which fresh connections are sent to dead
	// listeners.
	if b.handle != 0 {
		native.close(b.handle)
		b.handle = 0
	}
	for _, ln := range b.listeners {
		_ = ln.Close()
	}
	b.listeners = nil
	for _, c := range b.udp {
		_ = c.Close()
	}
	b.udp = nil
}
