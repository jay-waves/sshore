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
	Start(context.Context, netip.Addr, uint16, Protocol, Dialer, bool) (*Session, error)
	Release(*Session)
	Close()
}

// Protocol is a set of imported transport protocols.
type Protocol uint8

const (
	ProtocolTCP Protocol = 1 << iota
	ProtocolUDP
)

// ReverseAddress is the remote-visible virtual address of the connected
// client. The Linux eBPF hook captures only this exact address.
const ReverseAddress = "127.0.0.2"

func (p Protocol) valid() bool { return p != 0 && p&^(ProtocolTCP|ProtocolUDP) == 0 }

// Network owns the shared tunnel for the lifetime of the account daemon.
type Network struct {
	mu     sync.Mutex
	tunnel Tunnel
	closed bool
	failed bool

	hostsMu sync.RWMutex
	hosts   map[netip.Addr]*Session
	// hostsSnapshot is immutable after publication; route reads avoid hostsMu.
	hostsSnapshot atomic.Pointer[map[netip.Addr]*Session]
}

func (n *Network) addHost(session *Session) {
	n.hostsMu.Lock()
	defer n.hostsMu.Unlock()
	if n.hosts == nil {
		n.hosts = make(map[netip.Addr]*Session)
	}
	n.hosts[session.host] = session
	n.publishHostsLocked()
}

func (n *Network) removeHost(addr netip.Addr) {
	n.hostsMu.Lock()
	defer n.hostsMu.Unlock()
	delete(n.hosts, addr)
	n.publishHostsLocked()
}

func (n *Network) publishHostsLocked() {
	hosts := make(map[netip.Addr]*Session, len(n.hosts))
	for addr, session := range n.hosts {
		hosts[addr] = session
	}
	n.hostsSnapshot.Store(&hosts)
}

func (n *Network) host(addr netip.Addr) *Session {
	hosts := n.hostsSnapshot.Load()
	if hosts == nil {
		return nil
	}
	return (*hosts)[addr]
}

// Session owns the flows for one SSH peer address.
type Session struct {
	network  *Network
	tunnel   Tunnel
	dialer   Dialer
	ctx      context.Context
	cancel   context.CancelFunc
	host     netip.Addr
	sshPort  uint16
	protocol Protocol
	reverse  bool

	workerMu sync.Mutex
	closing  bool
	workers  sync.WaitGroup
	close    sync.Once
}

func (n *Network) Start(parent context.Context, addr netip.Addr, sshPort uint16, protocol Protocol, dialer Dialer) (*Session, error) {
	return n.start(parent, addr, sshPort, protocol, dialer, false)
}

func (n *Network) StartReverse(parent context.Context, protocol Protocol, dialer Dialer) (*Session, error) {
	return n.start(parent, netip.MustParseAddr(ReverseAddress), 0, protocol, dialer, true)
}

func (n *Network) start(parent context.Context, addr netip.Addr, sshPort uint16, protocol Protocol, dialer Dialer, reverse bool) (*Session, error) {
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
	if !protocol.valid() {
		return nil, fmt.Errorf("invalid network protocol selection %d", protocol)
	}
	if !addr.Is4() || reverse && addr.String() != ReverseAddress || !reverse && !addr.IsGlobalUnicast() {
		return nil, fmt.Errorf("invalid SSH peer address %s", addr)
	}
	if protocol&ProtocolTCP != 0 && sshPort == 0 && !reverse {
		return nil, fmt.Errorf("invalid SSH peer port %d", sshPort)
	}
	if n.hosts[addr] != nil {
		return nil, fmt.Errorf("import address %s is already active", addr)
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
	session, err := n.tunnel.Start(parent, addr, sshPort, protocol, dialer, reverse)
	n.hostsMu.RLock()
	noHosts := len(n.hosts) == 0
	n.hostsMu.RUnlock()
	if err != nil && noHosts {
		n.tunnel.Close()
		n.tunnel = nil
	}
	return session, err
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
		n.removeHost(s.host)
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
