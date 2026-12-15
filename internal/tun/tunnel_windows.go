//go:build windows && amd64

package tun

import (
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/jay-waves/sshore/internal/tun/packetqueue"
	"golang.org/x/sys/windows"
)

const divertFlowLimit = 4096

type divertTuple struct{ src, dst netip.AddrPort }
type windowsTunnel struct {
	network    *Network
	mu         sync.RWMutex
	driver     *divertDriver
	listener   *net.TCPListener
	api        *divertAPI
	routes     uintptr
	relay      uint16
	udp        map[divertTuple]*udpMapping
	batch      packetqueue.Batch[udpReply]
	sendBuffer []byte
}

// WinDivert has no account scope. Hold a named object until the last
// protocol releases this address, including across Windows login sessions.
func reserveWindowsAddress(addr netip.Addr) (func(), error) {
	name, err := windows.UTF16PtrFromString("Global\\ssho-tunnel-" + addr.String())
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateMutex(nil, false, name)
	switch err {
	case windows.ERROR_ALREADY_EXISTS:
		windows.CloseHandle(h)
		return nil, nil
	case windows.ERROR_ACCESS_DENIED:
		return nil, nil
	case nil:
		return func() { windows.CloseHandle(h) }, nil
	default:
		return nil, err
	}
}

func newTunnel(n *Network) (Tunnel, bool, error) {
	n.reserve = reserveWindowsAddress
	api, err := loadDivert()
	if err != nil {
		return nil, false, err
	}
	routes, _, _ := syscall.SyscallN(api.create)
	if routes == 0 {
		return nil, false, windows.ERROR_NOT_ENOUGH_MEMORY
	}
	return &windowsTunnel{network: n, api: api, routes: routes, udp: make(map[divertTuple]*udpMapping)}, true, nil
}

func (c *windowsTunnel) Start(s *Session) error {
	if s.resource.Reverse {
		return fmt.Errorf("reverse tunnels require Linux")
	}
	if c.listener == nil && s.protocol&ProtocolTCP != 0 {
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return err
		}
		c.listener = listener
		c.relay = listener.Addr().(*net.TCPAddr).AddrPort().Port()
		go c.accept(listener)
	}
	if s.protocol&ProtocolTCP != 0 {
		c.host(s.host, c.relay)
	}
	if err := c.configure(nil); err != nil {
		if s.protocol&ProtocolTCP != 0 {
			c.host(s.host, 0)
		}
		return err
	}
	return nil
}

func (c *windowsTunnel) configure(exclude *Session) error {
	var terms []string
	for _, s := range c.network.hosts {
		if s == exclude {
			continue
		}
		if s.protocol&ProtocolTCP != 0 {
			terms = append(terms, fmt.Sprintf("(tcp and ip.DstAddr == %s)", s.host))
		}
		if s.protocol&ProtocolUDP != 0 {
			terms = append(terms, fmt.Sprintf("(udp and ip.DstAddr == %s)", s.host))
		}
	}
	var next *divertDriver
	if len(terms) != 0 {
		sort.Strings(terms)
		priority := int16(1)
		c.mu.Lock()
		if c.driver != nil && c.driver.priority == priority {
			priority++
		}
		c.mu.Unlock()
		var err error
		next, err = openDivert("outbound and loopback and ip and !impostor and ("+strings.Join(terms, " or ")+")", priority)
		if err != nil {
			return err
		}
	}
	c.mu.Lock()
	old := c.driver
	c.driver = next
	c.mu.Unlock()
	if next != nil {
		go c.read(next)
	}
	if old != nil {
		old.dispose()
	}
	return nil
}

func (c *windowsTunnel) Release(s *Session) {
	if err := c.configure(s); err != nil {
		log.Printf("update WinDivert filter: %v", err)
	}
	if s.protocol&ProtocolTCP != 0 {
		c.host(s.host, 0)
	}
}

func ipWord(ip netip.Addr) uintptr {
	a := ip.As4()
	return uintptr(binary.LittleEndian.Uint32(a[:]))
}
func (c *windowsTunnel) host(ip netip.Addr, relay uint16) {
	syscall.SyscallN(c.api.host, c.routes, ipWord(ip), uintptr(relay))
}

func (c *windowsTunnel) Close() {
	if c.listener != nil {
		_ = c.listener.Close()
	}
	c.mu.Lock()
	d := c.driver
	c.driver = nil
	c.mu.Unlock()
	if d != nil {
		d.dispose()
	}
	c.mu.Lock()
	syscall.SyscallN(c.api.destroy, c.routes)
	c.routes = 0
	c.mu.Unlock()
}

func (c *windowsTunnel) read(d *divertDriver) {
	defer close(d.done)
	buf := make([]byte, divertBatchSize*divertMaxPacketSize)
	var packets [divertBatchSize]divertDatagram
	for {
		n, err := d.pump(c.routes, buf, &packets)
		for _, m := range packets[:n] {
			key := divertTuple{netip.AddrPortFrom(netip.AddrFrom4(m.src), m.sport), netip.AddrPortFrom(netip.AddrFrom4(m.dst), m.dport)}
			if s := c.network.host(key.dst.Addr(), ProtocolUDP); s != nil && s.ctx.Err() == nil {
				c.queueUDP(s, key, m, buf[m.offset:m.offset+m.size])
			}
		}
		if err != nil {
			// Shutdown wakes the old reader after its queued packets drain.
			go c.tunnelFailed(d, err)
			return
		}
	}
}

func (c *windowsTunnel) tunnelFailed(d *divertDriver, err error) {
	c.network.mu.Lock()
	defer c.network.mu.Unlock()
	c.mu.Lock()
	active := c.driver == d
	c.mu.Unlock()
	if !active {
		return
	}
	log.Printf("WinDivert capture failed: %v", err)
	c.network.failed = true
	for _, s := range c.network.hosts {
		s.cancel()
	}
}

func (c *windowsTunnel) accept(listener *net.TCPListener) {
	for {
		conn, err := listener.AcceptTCP()
		if err != nil {
			return
		}
		peer := conn.RemoteAddr().(*net.TCPAddr).AddrPort()
		c.mu.RLock()
		s := c.network.host(peer.Addr(), ProtocolTCP)
		var port uintptr
		if c.routes != 0 && s != nil && s.ctx.Err() == nil {
			port, _, _ = syscall.SyscallN(c.api.claim, c.routes, ipWord(peer.Addr()), uintptr(peer.Port()), 0)
		}
		c.mu.RUnlock()
		if port == 0 || !s.startWorker(func() {
			// Release waits for workers before retiring this host's native routes.
			defer syscall.SyscallN(c.api.claim, c.routes, ipWord(peer.Addr()), uintptr(peer.Port()), 1)
			s.relayTCP(conn, netip.AddrPortFrom(peer.Addr(), uint16(port)))
		}) {
			_ = conn.Close()
		}
	}
}
