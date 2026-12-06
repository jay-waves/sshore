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

// Network owns the shared TUN and stack for the lifetime of the account daemon.
type Network struct {
	mu     sync.Mutex
	device networkDevice
	stack  *stack.Stack
	prefix netip.Prefix
	closed bool
	failed bool

	hostsMu sync.RWMutex
	hosts   map[netip.Addr]*Session
}

const DefaultSubnet = "172.30.0.0/24"

// Session owns the flows for one virtual address.
type Session struct {
	network *Network
	dialer  Dialer
	ctx     context.Context
	cancel  context.CancelFunc
	host    netip.Addr

	workerMu sync.Mutex
	closing  bool
	workers  sync.WaitGroup
	close    sync.Once
}

func (n *Network) Start(parent context.Context, prefix netip.Prefix, addr netip.Addr, dialer Dialer) (*Session, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return nil, fmt.Errorf("shared TUN is shutting down")
	}
	if n.failed {
		return nil, fmt.Errorf("shared TUN is recovering from a device failure")
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if n.device != nil && n.prefix != prefix {
		return nil, fmt.Errorf("active network imports use %s", n.prefix)
	}
	local := prefix.Addr().Next()
	if !prefix.Contains(addr.Next()) || addr == prefix.Addr() || addr == local {
		return nil, fmt.Errorf("invalid import address %s for %s", addr, prefix)
	}
	if n.hosts[addr] != nil {
		return nil, fmt.Errorf("import address %s is already active", addr)
	}
	if n.device == nil {
		if err := checkSubnet(prefix); err != nil {
			return nil, err
		}
		device, err := openDevice("ssho-tun", 1420)
		if err != nil {
			return nil, fmt.Errorf("open shared TUN (requires network administration privileges): %w", err)
		}
		if err := configureSubnet(device.Name(), netip.PrefixFrom(local, prefix.Bits())); err != nil {
			device.Close()
			return nil, err
		}
		stack, err := createStack(device, n)
		if err != nil {
			removeSubnet(device.Name(), netip.PrefixFrom(local, prefix.Bits()))
			device.Close()
			return nil, fmt.Errorf("create userspace network stack: %w", err)
		}
		n.device, n.stack, n.prefix = device, stack, prefix
		n.hostsMu.Lock()
		n.hosts = make(map[netip.Addr]*Session)
		n.hostsMu.Unlock()
		if device, ok := device.(interface{ Done() <-chan struct{} }); ok {
			go n.watchDevice(device.Done())
		}
	}
	ctx, cancel := context.WithCancel(parent)
	s := &Session{network: n, dialer: dialer, ctx: ctx, cancel: cancel, host: addr}
	n.hostsMu.Lock()
	n.hosts[addr] = s
	n.hostsMu.Unlock()
	return s, nil
}

func (n *Network) watchDevice(done <-chan struct{}) {
	<-done
	n.mu.Lock()
	defer n.mu.Unlock()
	if current, ok := n.device.(interface{ Done() <-chan struct{} }); ok && current.Done() == done {
		n.failed = true
		for _, session := range n.hosts {
			session.cancel()
		}
		if len(n.hosts) == 0 {
			n.closeDevice()
		}
	}
}

func (s *Session) Addr() netip.Addr      { return s.host }
func (s *Session) Done() <-chan struct{} { return s.ctx.Done() }

func (n *Network) target(id stack.TransportEndpointID) (*Session, netip.AddrPort) {
	ip, _ := netip.AddrFromSlice(id.LocalAddress.AsSlice())
	n.hostsMu.RLock()
	session := n.hosts[ip]
	n.hostsMu.RUnlock()
	return session, netip.AddrPortFrom(ip, id.LocalPort)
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

// Close releases this host after its flows have stopped.
func (s *Session) Close() {
	s.close.Do(func() {
		s.workerMu.Lock()
		s.closing = true
		s.workerMu.Unlock()
		s.cancel()
		s.workers.Wait()

		n := s.network
		n.mu.Lock()
		defer n.mu.Unlock()
		n.hostsMu.Lock()
		delete(n.hosts, s.host)
		n.hostsMu.Unlock()
		if n.failed && len(n.hosts) == 0 {
			n.closeDevice()
		}
	})
}

func (n *Network) Close() {
	n.mu.Lock()
	n.closed = true
	sessions := make([]*Session, 0, len(n.hosts))
	for _, session := range n.hosts {
		session.cancel()
		sessions = append(sessions, session)
	}
	n.mu.Unlock()
	for _, session := range sessions {
		session.Close()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.device != nil {
		n.closeDevice()
	}
}

// The owner lock prevents a new adapter from opening before teardown finishes.
func (n *Network) closeDevice() {
	removeSubnet(n.device.Name(), netip.PrefixFrom(n.prefix.Addr().Next(), n.prefix.Bits()))
	n.stack.Close()
	n.device.Close()
	n.stack.Wait()
	n.device, n.stack, n.failed = nil, nil, false
}
