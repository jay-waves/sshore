// Package dev forwards traffic addressed to imported SSH hosts through their
// SSH stream multiplexers using the platform's network capture backend.
package tun

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
)

// Dialer opens a flow through the SSH connection selected by destination IP.
// TCP connections carry an ordered byte stream. UDP connections preserve
// packet boundaries and return replies from the same remote association.
type Dialer interface {
	DialTCP(context.Context, netip.AddrPort) (net.Conn, error)
	DialUDP(context.Context, netip.AddrPort) (net.PacketConn, error)
}

type networkCapture interface {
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

// Network owns the shared network capture for the lifetime of the account daemon.
type Network struct {
	mu      sync.Mutex
	capture networkCapture
	closed  bool
	failed  bool

	hostsMu sync.RWMutex
	hosts   map[netip.Addr]*Session
}

// Session owns the flows for one SSH peer address.
type Session struct {
	network  *Network
	capture  networkCapture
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
		return nil, fmt.Errorf("shared network capture is shutting down")
	}
	if n.failed {
		return nil, fmt.Errorf("shared network capture is recovering from a backend failure")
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
	if n.capture == nil {
		capture, supported, err := newNetworkCapture(n)
		if err != nil {
			return nil, err
		}
		if !supported {
			return nil, fmt.Errorf("network capture is unsupported on this platform")
		}
		n.capture = capture
	}
	session, err := n.capture.Start(parent, addr, sshPort, protocol, dialer, reverse)
	n.hostsMu.RLock()
	noHosts := len(n.hosts) == 0
	n.hostsMu.RUnlock()
	if err != nil && noHosts {
		n.capture.Close()
		n.capture = nil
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
		if s.capture != nil {
			s.capture.Release(s)
		}
		n.hostsMu.Lock()
		delete(n.hosts, s.host)
		n.hostsMu.Unlock()
		if n.failed && len(n.hosts) == 0 && n.capture != nil {
			n.capture.Close()
			n.capture, n.failed = nil, false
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
	if n.capture != nil {
		n.capture.Close()
		n.capture = nil
	}
}
