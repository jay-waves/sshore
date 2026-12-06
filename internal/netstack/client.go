// Package netstack sends traffic addressed to imported SSH hosts through their
// SSH stream multiplexers using a userspace IP stack.
package netstack

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"

	"github.com/xjasonlyu/tun2socks/v2/core"
	"github.com/xjasonlyu/tun2socks/v2/core/adapter"
	"github.com/xjasonlyu/tun2socks/v2/core/device"
	"github.com/xjasonlyu/tun2socks/v2/core/device/tun"
	M "github.com/xjasonlyu/tun2socks/v2/metadata"
	"github.com/xjasonlyu/tun2socks/v2/proxy"
	"github.com/xjasonlyu/tun2socks/v2/tunnel"
	"github.com/xjasonlyu/tun2socks/v2/tunnel/statistic"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// Dialer opens a flow through the SSH connection selected by destination IP.
// TCP connections carry an ordered byte stream. UDP connections must preserve
// packet boundaries and return replies from the same remote association.
type Dialer interface {
	DialTCP(context.Context, netip.AddrPort) (net.Conn, error)
	DialUDP(context.Context, netip.AddrPort) (net.PacketConn, error)
}

// Session owns one TUN device and its gVisor network stack. The operating
// system interface address and routes are configured by AddHost and removed
// by Close.
type Session struct {
	device device.Device
	stack  *stack.Stack
	proxy  *flowProxy
	tunnel *tunnel.Tunnel
	mu     sync.Mutex
	close  sync.Once
	local  netip.Addr
	routes map[netip.Addr]struct{}
}

// Start creates the shared client TUN. Each imported host is assigned a /32
// route with AddHost. The TUN must be opened with sufficient network privileges.
func Start(ctx context.Context, name string, localIP netip.Addr, dialer Dialer) (*Session, error) {
	if !localIP.IsValid() || !localIP.Is4() || dialer == nil {
		return nil, fmt.Errorf("netstack requires an IPv4 local address and dialer")
	}
	dev, err := tun.Open(name, 1420)
	if err != nil {
		return nil, fmt.Errorf("open TUN device: %w", err)
	}
	proxy := &flowProxy{dialer: dialer}
	forwarder := tunnel.New(proxy, statistic.DefaultManager)
	stack, err := core.CreateStack(&core.Config{LinkEndpoint: dev, TransportHandler: forwarder})
	if err != nil {
		dev.Close()
		return nil, fmt.Errorf("create userspace network stack: %w", err)
	}
	forwarder.ProcessAsync()
	s := &Session{device: dev, stack: stack, proxy: proxy, tunnel: forwarder, local: localIP, routes: make(map[netip.Addr]struct{})}
	if err := configureLocalAddress(dev.Name(), localIP); err != nil {
		s.Close()
		return nil, err
	}
	go func() {
		<-ctx.Done()
		_ = s.Close()
	}()
	return s, nil
}

// AddHost directs packets for hostIP through this TUN and makes the mapping
// visible to the dialer before returning.
func (s *Session) AddHost(hostIP netip.Addr) error {
	if !hostIP.IsValid() || !hostIP.Is4() || hostIP == s.local {
		return fmt.Errorf("invalid imported host IP %q", hostIP)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.routes[hostIP]; exists {
		return nil
	}
	if err := addHostRoute(s.device.Name(), hostIP); err != nil {
		return err
	}
	s.proxy.add(hostIP)
	s.routes[hostIP] = struct{}{}
	return nil
}

// Close removes imported host routes and releases the device and stack.
func (s *Session) Close() error {
	s.close.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for ip := range s.routes {
			removeHostRoute(s.device.Name(), ip)
			s.proxy.remove(ip)
			delete(s.routes, ip)
		}
		removeLocalAddress(s.device.Name(), s.local)
		s.tunnel.Close()
		s.stack.Close()
		s.stack.Wait()
		s.device.Close()
	})
	return nil
}

type flowProxy struct {
	dialer Dialer
	mu     sync.RWMutex
	hosts  map[netip.Addr]struct{}
}

func (p *flowProxy) add(ip netip.Addr) {
	p.mu.Lock()
	if p.hosts == nil {
		p.hosts = make(map[netip.Addr]struct{})
	}
	p.hosts[ip] = struct{}{}
	p.mu.Unlock()
}

func (p *flowProxy) remove(ip netip.Addr) {
	p.mu.Lock()
	delete(p.hosts, ip)
	p.mu.Unlock()
}

func (p *flowProxy) destination(metadata *M.Metadata) (netip.AddrPort, error) {
	addr := metadata.DestinationAddrPort()
	p.mu.RLock()
	_, ok := p.hosts[addr.Addr()]
	p.mu.RUnlock()
	if !ok {
		return netip.AddrPort{}, fmt.Errorf("destination %s is not an imported SSH host", addr.Addr())
	}
	return addr, nil
}

func (p *flowProxy) DialContext(ctx context.Context, metadata *M.Metadata) (net.Conn, error) {
	addr, err := p.destination(metadata)
	if err != nil {
		return nil, err
	}
	return p.dialer.DialTCP(ctx, addr)
}

func (p *flowProxy) DialUDP(metadata *M.Metadata) (net.PacketConn, error) {
	addr, err := p.destination(metadata)
	if err != nil {
		return nil, err
	}
	return p.dialer.DialUDP(context.Background(), addr)
}

var _ adapter.TransportHandler = (*tunnel.Tunnel)(nil)
var _ proxy.Proxy = (*flowProxy)(nil)
