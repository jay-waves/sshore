// Package tun forwards traffic addressed to imported SSH hosts through their
// SSH stream multiplexers using the platform's tunnel backend.
package tun

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
)

// Dialer opens a flow through the SSH connection selected by destination IP.
// TCP connections carry an ordered byte stream. UDP connections preserve
// packet boundaries and return replies from the same remote association.
type Dialer interface {
	DialTCP(context.Context, netip.AddrPort) (net.Conn, error)
	DialUDP(context.Context, netip.AddrPort) (net.PacketConn, error)
}

// Tunnel installs and removes the platform's forwarding rules.
type Tunnel interface {
	Start(*Session) error
	Release(*Session)
	Close()
}

// Protocol selects a forwarding profile. Only its transport bits reach dest4.
type Protocol uint8

const (
	ProtocolTCP Protocol = 1 << iota
	ProtocolUDP
	ProtocolDNS           = ProtocolTCP | ProtocolUDP
	ProtocolQUIC Protocol = 4 // Profile only. Never passed to capture drivers.
)

func ParseProtocol(name string) Protocol {
	switch name {
	case "tcp":
		return ProtocolTCP
	case "udp":
		return ProtocolUDP
	case "dns":
		return ProtocolDNS
	case "quic":
		return ProtocolQUIC
	}
	return 0
}

func (p Protocol) transports() Protocol {
	if p == ProtocolQUIC {
		return ProtocolUDP
	}
	return p
}

// Resource identifies one imported address on the machine running the capture.
type Resource struct {
	Host       string
	SSHUser    string
	SSHAddress string
	Target     netip.Addr
	Reverse    bool
}

var virtualPool = netip.MustParsePrefix("127.9.0.0/16")

func IsVirtual(addr netip.Addr) bool { return virtualPool.Contains(addr) }

func ValidTarget(addr netip.Addr) bool {
	return addr.Is4() && (addr.IsGlobalUnicast() || addr.IsLoopback()) && !IsVirtual(addr)
}

type route struct {
	addr     netip.Addr
	protocol Protocol
}

// Network owns the shared tunnel for the lifetime of the account daemon.
type Network struct {
	mu     sync.Mutex
	tunnel Tunnel
	closed bool
	failed bool

	// Windows captures machine-wide. Its worker reserves each address across accounts.
	reserve func(netip.Addr) (release func(), err error)
	next    uint16
	hosts   map[route]*Session
	// Writers hold mu. Packet handlers read immutable snapshots without blocking.
	hostsSnapshot atomic.Pointer[map[route]*Session]
}

func (n *Network) publishHostsLocked() {
	// Keep one ownership record per task and publish one lookup per transport.
	hosts := make(map[route]*Session, len(n.hosts))
	for key, s := range n.hosts {
		for _, transport := range []Protocol{ProtocolTCP, ProtocolUDP} {
			if key.protocol&transport != 0 {
				hosts[route{key.addr, transport}] = s
			}
		}
	}
	n.hostsSnapshot.Store(&hosts)
}

func (n *Network) host(addr netip.Addr, protocol Protocol) *Session {
	hosts := n.hostsSnapshot.Load()
	if hosts == nil {
		return nil
	}
	return (*hosts)[route{addr, protocol}]
}

// A resource holds its address until its last protocol is released. Rotate
// through the pool so recently closed flows do not immediately hit a new host.
func (n *Network) address(resource Resource, protocol Protocol) (netip.Addr, func(), error) {
	for key, session := range n.hosts {
		if session.resource != resource {
			continue
		}
		if n.occupied(key.addr, protocol) {
			return netip.Addr{}, nil, fmt.Errorf("tunnel already active at %s for this protocol", key.addr)
		}
		return key.addr, session.releaseAddr, nil
	}
	for range 65534 {
		n.next++
		if n.next == 65535 {
			n.next = 1
		}
		ip := virtualPool.Addr().As4()
		ip[2], ip[3] = byte(n.next>>8), byte(n.next)
		addr := netip.AddrFrom4(ip)
		if n.inUse(addr) {
			continue
		}
		if n.reserve == nil {
			return addr, nil, nil
		}
		release, err := n.reserve(addr)
		if err != nil {
			return netip.Addr{}, nil, err
		}
		if release != nil {
			return addr, release, nil
		}
	}
	return netip.Addr{}, nil, fmt.Errorf("tunnel address pool exhausted")
}

func (n *Network) inUse(addr netip.Addr) bool {
	return n.occupied(addr, ProtocolTCP|ProtocolUDP)
}

func (n *Network) occupied(addr netip.Addr, mask Protocol) bool {
	return mask&ProtocolTCP != 0 && n.host(addr, ProtocolTCP) != nil ||
		mask&ProtocolUDP != 0 && n.host(addr, ProtocolUDP) != nil
}

func (n *Network) remove(s *Session) {
	delete(n.hosts, route{s.host, s.protocol})
	n.publishHostsLocked()
	if s.releaseAddr != nil && !n.inUse(s.host) {
		s.releaseAddr()
	}
}

// Session owns the flows for one resource and protocol.
type Session struct {
	releaseAddr func()
	network     *Network
	tunnel      Tunnel
	dialer      Dialer
	ctx         context.Context
	cancel      context.CancelFunc
	host        netip.Addr
	resource    Resource
	lowLatency  bool
	protocol    Protocol

	workerMu sync.Mutex
	closing  bool
	workers  sync.WaitGroup
	close    sync.Once
}

func (n *Network) Start(parent context.Context, resource Resource, protocol Protocol, dialer Dialer) (*Session, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return nil, fmt.Errorf("shared tunnel is shutting down")
	}
	if n.failed {
		return nil, fmt.Errorf("shared tunnel is recovering from a backend failure")
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	lowLatency := protocol == ProtocolQUIC
	protocol = protocol.transports()
	if protocol == 0 || protocol&^(ProtocolTCP|ProtocolUDP) != 0 || resource.Host == "" || !ValidTarget(resource.Target) {
		return nil, fmt.Errorf("invalid tunnel resource or protocol")
	}
	if n.tunnel == nil {
		tunnel, supported, err := newTunnel(n)
		if err != nil {
			return nil, err
		}
		if !supported {
			return nil, fmt.Errorf("tunnels are unsupported on this platform")
		}
		n.tunnel = tunnel
	}
	addr, release, err := n.address(resource, protocol)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	session := &Session{
		releaseAddr: release, network: n, tunnel: n.tunnel, ctx: ctx, cancel: cancel,
		resource: resource, host: addr, protocol: protocol, lowLatency: lowLatency, dialer: dialer,
	}
	if n.hosts == nil {
		n.hosts = make(map[route]*Session)
	}
	n.hosts[route{addr, protocol}] = session
	n.publishHostsLocked()
	if err := n.tunnel.Start(session); err != nil {
		cancel()
		n.remove(session)
		if len(n.hosts) == 0 {
			n.tunnel.Close()
			n.tunnel = nil
		}
		return nil, err
	}
	return session, nil
}

func (s *Session) Addr() netip.Addr      { return s.host }
func (s *Session) Done() <-chan struct{} { return s.ctx.Done() }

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
		if s.tunnel != nil {
			s.tunnel.Release(s)
		}
		n.remove(s)
		if n.failed && len(n.hosts) == 0 && n.tunnel != nil {
			n.tunnel.Close()
			n.tunnel, n.failed = nil, false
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
	if n.tunnel != nil {
		n.tunnel.Close()
		n.tunnel = nil
	}
}
