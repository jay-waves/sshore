// Package dev sends traffic addressed to imported SSH hosts through their
// SSH stream multiplexers using a gVisor userspace IP stack.
package dev

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"

	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// Dialer opens a flow through the SSH connection selected by destination IP.
// TCP connections carry an ordered byte stream. UDP connections preserve
// packet boundaries and return replies from the same remote association.
type Dialer interface {
	DialTCP(context.Context, netip.AddrPort) (net.Conn, error)
	DialUDP(context.Context, netip.AddrPort) (net.PacketConn, error)
}

type networkDevice interface {
	stack.LinkEndpoint
	Name() string
	Close()
}

// Session owns one TUN device and its gVisor network stack. The operating
// system interface address and routes are configured by AddHost and removed
// by Close.
type Session struct {
	device networkDevice
	stack  *stack.Stack
	dialer Dialer
	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.RWMutex
	local  netip.Addr
	routes map[netip.Addr]struct{}
	closed bool

	workerMu sync.Mutex
	closing  bool
	workers  sync.WaitGroup
	close    sync.Once
}

// Start creates the TUN device for one network import. AddHost assigns its /32
// route. The TUN must be opened with sufficient network privileges.
func Start(parent context.Context, name string, localIP netip.Addr, dialer Dialer) (*Session, error) {
	if !localIP.IsValid() || !localIP.Is4() || dialer == nil {
		return nil, fmt.Errorf("netstack requires an IPv4 local address and dialer")
	}
	dev, err := openDevice(name, 1420)
	if err != nil {
		return nil, fmt.Errorf("open TUN device: %w", err)
	}
	ctx, cancel := context.WithCancel(parent)
	s := &Session{device: dev, dialer: dialer, ctx: ctx, cancel: cancel, local: localIP, routes: make(map[netip.Addr]struct{})}
	s.stack, err = createStack(dev, s)
	if err != nil {
		cancel()
		dev.Close()
		return nil, fmt.Errorf("create userspace network stack: %w", err)
	}
	if err := configureLocalAddress(dev.Name(), localIP); err != nil {
		_ = s.Close()
		return nil, err
	}
	go func() {
		if failed, ok := dev.(interface{ Done() <-chan struct{} }); ok {
			select {
			case <-ctx.Done():
			case <-failed.Done():
				cancel()
			}
		} else {
			<-ctx.Done()
		}
		_ = s.Close()
	}()
	return s, nil
}

// AddHost directs packets for hostIP through this TUN and allows its transport
// flows to open SSH streams before returning.
func (s *Session) AddHost(hostIP netip.Addr) error {
	if !hostIP.IsValid() || !hostIP.Is4() || hostIP == s.local {
		return fmt.Errorf("invalid imported host IP %q", hostIP)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("network import is closed")
	}
	if _, exists := s.routes[hostIP]; exists {
		return nil
	}
	if err := addHostRoute(s.device.Name(), hostIP); err != nil {
		return err
	}
	s.routes[hostIP] = struct{}{}
	return nil
}

func (s *Session) target(id stack.TransportEndpointID) (netip.AddrPort, bool) {
	ip, ok := netip.AddrFromSlice(id.LocalAddress.AsSlice())
	if !ok || !ip.Is4() {
		return netip.AddrPort{}, false
	}
	target := netip.AddrPortFrom(ip, id.LocalPort)
	s.mu.RLock()
	_, imported := s.routes[ip]
	s.mu.RUnlock()
	return target, imported
}

func (s *Session) startWorker(run func()) bool {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	if s.closing {
		return false
	}
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		run()
	}()
	return true
}

// Close removes imported host routes and releases the device and stack.
func (s *Session) Close() error {
	s.close.Do(func() {
		s.workerMu.Lock()
		s.closing = true
		s.workerMu.Unlock()

		s.mu.Lock()
		s.closed = true
		s.cancel()
		routes := make([]netip.Addr, 0, len(s.routes))
		for ip := range s.routes {
			routes = append(routes, ip)
		}
		s.routes = make(map[netip.Addr]struct{})
		s.mu.Unlock()

		for _, ip := range routes {
			removeHostRoute(s.device.Name(), ip)
		}
		removeLocalAddress(s.device.Name(), s.local)
		s.stack.Close()
		s.device.Close()
		s.stack.Wait()
		s.workers.Wait()
	})
	return nil
}
