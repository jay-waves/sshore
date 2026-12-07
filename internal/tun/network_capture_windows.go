//go:build windows && amd64

package tun

import (
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

const divertOutbound uint32 = 1 << 17
const divertFlowLimit = 4096

type divertTuple struct{ src, dst netip.AddrPort }
type tcpMapping struct {
	original, reflected divertTuple
	session             *Session
	sequence            uint32
	expires             time.Time
	claimed             bool
}

type windowsNetworkCapture struct {
	network          *Network
	mu               sync.Mutex
	driver           *divertDriver
	listener         *net.TCPListener
	relay            uint16
	forward, reverse map[divertTuple]*tcpMapping
	udp              map[divertTuple]*udpMapping
	next             uint16
}

func newNetworkCapture(n *Network) (networkCapture, bool, error) {
	return &windowsNetworkCapture{network: n, forward: make(map[divertTuple]*tcpMapping), reverse: make(map[divertTuple]*tcpMapping), udp: make(map[divertTuple]*udpMapping), next: 49152}, true, nil
}

func (c *windowsNetworkCapture) Start(parent context.Context, addr netip.Addr, sshPort uint16, protocol Protocol, dialer Dialer, reverse bool) (*Session, error) {
	if reverse {
		return nil, fmt.Errorf("reverse network capture is currently supported on Linux only")
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if c.listener == nil && protocol&ProtocolTCP != 0 {
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{})
		if err != nil {
			return nil, err
		}
		c.listener = listener
		c.relay = listener.Addr().(*net.TCPAddr).AddrPort().Port()
		go c.accept(listener)
	}
	ctx, cancel := context.WithCancel(parent)
	session := &Session{network: c.network, capture: c, dialer: dialer, ctx: ctx, cancel: cancel, host: addr, sshPort: sshPort, protocol: protocol, reverse: reverse}
	c.network.hostsMu.Lock()
	if c.network.hosts == nil {
		c.network.hosts = make(map[netip.Addr]*Session)
	}
	c.network.hosts[addr] = session
	c.network.hostsMu.Unlock()
	if err := c.configure(nil); err != nil {
		cancel()
		c.network.hostsMu.Lock()
		delete(c.network.hosts, addr)
		c.network.hostsMu.Unlock()
		return nil, err
	}
	return session, nil
}

func (c *windowsNetworkCapture) configure(exclude *Session) error {
	var terms []string
	c.network.hostsMu.RLock()
	for _, s := range c.network.hosts {
		if s == exclude {
			continue
		}
		if s.protocol&ProtocolTCP != 0 {
			terms = append(terms, fmt.Sprintf("(tcp and !loopback and ip.DstAddr == %s and tcp.DstPort != %d)", s.host, s.sshPort))
		}
		if s.protocol&ProtocolUDP != 0 {
			terms = append(terms, fmt.Sprintf("(udp and ip.DstAddr == %s)", s.host))
		}
	}
	c.network.hostsMu.RUnlock()
	var next *divertDriver
	if len(terms) != 0 {
		if c.relay != 0 {
			terms = append(terms, fmt.Sprintf("(tcp and tcp.SrcPort == %d and !loopback)", c.relay))
		}
		sort.Strings(terms)
		priority := int16(1)
		c.mu.Lock()
		if c.driver != nil && c.driver.priority == priority {
			priority++
		}
		c.mu.Unlock()
		var err error
		next, err = openDivert("outbound and ip and !impostor and ("+strings.Join(terms, " or ")+")", priority)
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

func (c *windowsNetworkCapture) Release(s *Session) {
	if err := c.configure(s); err != nil {
		log.Printf("update WinDivert filter: %v", err)
	}
}

func (c *windowsNetworkCapture) Close() {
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
}

func (c *windowsNetworkCapture) read(d *divertDriver) {
	defer close(d.done)
	buf := make([]byte, divertBatchSize*divertMaxPacketSize)
	addresses := make([]divertAddress, divertBatchSize)
	for {
		bytes, count, err := d.receiveBatch(buf, addresses)
		if err == nil {
			err = c.processBatch(d, buf[:bytes], addresses[:count])
		}
		if err != nil {
			// Shutdown and filter replacement close the old handle to wake RecvEx.
			go c.captureFailed(d, err)
			return
		}
	}
}

func (c *windowsNetworkCapture) captureFailed(d *divertDriver, err error) {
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
	c.network.hostsMu.RLock()
	for _, s := range c.network.hosts {
		s.cancel()
	}
	c.network.hostsMu.RUnlock()
}

func (c *windowsNetworkCapture) processBatch(d *divertDriver, data []byte, addresses []divertAddress) error {
	out := data[:0]
	send := addresses[:0]
	for i := range addresses {
		size, ok := divertPacketLength(data)
		if !ok {
			return fmt.Errorf("invalid WinDivert packet boundary")
		}
		packet, addr := data[:size], addresses[i]
		data = data[size:]
		keep, modified := c.process(packet, &addr)
		if !keep {
			continue
		}
		if modified {
			if err := d.calculateChecksums(packet, &addr); err != nil {
				return err
			}
		}
		out = append(out, packet...)
		send = append(send, addr)
	}
	if len(data) != 0 {
		return fmt.Errorf("unexpected bytes in WinDivert batch")
	}
	return d.injectBatch(out, send)
}

func (c *windowsNetworkCapture) process(p []byte, addr *divertAddress) (keep, modified bool) {
	off := int(p[0]&15) * 4
	if p[0]>>4 != 4 || len(p) < off+8 || binary.BigEndian.Uint16(p[6:8])&0x3fff != 0 {
		return true, false
	}
	t := divertTuple{
		netip.AddrPortFrom(netip.AddrFrom4([4]byte(p[12:16])), binary.BigEndian.Uint16(p[off:])),
		netip.AddrPortFrom(netip.AddrFrom4([4]byte(p[16:20])), binary.BigEndian.Uint16(p[off+2:])),
	}
	switch p[9] {
	case 6:
		if len(p) < off+20 {
			return true, false
		}
		return c.translateTCP(p, off, t, addr)
	case 17:
		length := int(binary.BigEndian.Uint16(p[off+4:]))
		if length < 8 || off+length > len(p) {
			return true, false
		}
		s := c.session(t.dst.Addr(), ProtocolUDP)
		if s == nil {
			return true, false
		}
		c.queueUDP(s, t, *addr, p[off+8:off+length])
		return false, false
	}
	return true, false
}

func (c *windowsNetworkCapture) session(ip netip.Addr, protocol Protocol) *Session {
	c.network.hostsMu.RLock()
	s := c.network.hosts[ip]
	c.network.hostsMu.RUnlock()
	if s == nil || s.protocol&protocol == 0 || s.ctx.Err() != nil {
		return nil
	}
	return s
}

func (c *windowsNetworkCapture) translateTCP(p []byte, off int, t divertTuple, addr *divertAddress) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m := c.reverse[t]; m != nil {
		rewriteIPv4(p, off, m.original.dst, m.original.src)
		addr.Flags &^= divertOutbound
		return true, true
	}
	s := c.session(t.dst.Addr(), ProtocolTCP)
	if s == nil || t.dst.Port() == s.sshPort || t.src.Port() == c.relay {
		return true, false
	}
	syn := p[off+13]&0x12 == 0x02
	seq := binary.BigEndian.Uint32(p[off+4:])
	now := time.Now()
	m := c.forward[t]
	if m != nil && !m.expires.IsZero() && !now.Before(m.expires) {
		c.deleteTCP(m)
		m = nil
	}
	if m == nil {
		if !syn {
			return false, false
		}
		for _, f := range c.forward {
			if !f.expires.IsZero() && !now.Before(f.expires) {
				c.deleteTCP(f)
			}
		}
		if len(c.forward) >= divertFlowLimit {
			return false, false
		}
		for i := 0; i < 16384; i++ {
			port := c.next
			c.next++
			if c.next == 0 {
				c.next = 49152
			}
			if port == c.relay {
				continue
			}
			translated := divertTuple{netip.AddrPortFrom(t.dst.Addr(), port), netip.AddrPortFrom(t.src.Addr(), c.relay)}
			reverse := divertTuple{translated.dst, translated.src}
			if c.reverse[reverse] != nil {
				continue
			}
			m = &tcpMapping{original: t, reflected: translated, session: s, sequence: seq, expires: now.Add(2 * time.Minute)}
			c.forward[t], c.reverse[reverse] = m, m
			break
		}
	}
	if m == nil || m.session != s || syn && m.sequence != seq {
		return false, false
	}
	rewriteIPv4(p, off, m.reflected.src, m.reflected.dst)
	addr.Flags &^= divertOutbound
	return true, true
}

func (c *windowsNetworkCapture) deleteTCP(m *tcpMapping) {
	delete(c.forward, m.original)
	delete(c.reverse, divertTuple{m.reflected.dst, m.reflected.src})
}

func rewriteIPv4(p []byte, off int, src, dst netip.AddrPort) {
	a, b := src.Addr().As4(), dst.Addr().As4()
	copy(p[12:16], a[:])
	copy(p[16:20], b[:])
	binary.BigEndian.PutUint16(p[off:], src.Port())
	binary.BigEndian.PutUint16(p[off+2:], dst.Port())
}

func (c *windowsNetworkCapture) accept(listener *net.TCPListener) {
	for {
		conn, err := listener.AcceptTCP()
		if err != nil {
			return
		}
		key := divertTuple{conn.LocalAddr().(*net.TCPAddr).AddrPort(), conn.RemoteAddr().(*net.TCPAddr).AddrPort()}
		c.mu.Lock()
		m := c.reverse[key]
		claimed := m != nil && !m.claimed && m.session.ctx.Err() == nil && time.Now().Before(m.expires)
		if claimed {
			m.claimed = true
			m.expires = time.Time{}
		}
		c.mu.Unlock()
		if !claimed {
			_ = conn.Close()
			continue
		}
		if !m.session.startWorker(func() {
			defer c.finishTCP(m)
			m.session.relayTCP(conn, m.original.dst)
		}) {
			_ = conn.Close()
			c.finishTCP(m)
		}
	}
}

func (c *windowsNetworkCapture) finishTCP(m *tcpMapping) {
	c.mu.Lock()
	m.expires = time.Now().Add(2 * time.Minute)
	c.mu.Unlock()
}

func divertPacketLength(packet []byte) (int, bool) {
	if len(packet) == 0 {
		return 0, false
	}
	switch packet[0] >> 4 {
	case 4:
		if len(packet) < 20 {
			return 0, false
		}
		headerLength := int(packet[0]&15) * 4
		length := int(binary.BigEndian.Uint16(packet[2:4]))
		if headerLength < 20 || length < headerLength || length > len(packet) {
			return 0, false
		}
		return length, true
	case 6:
		if len(packet) < 40 {
			return 0, false
		}
		length := 40 + int(binary.BigEndian.Uint16(packet[4:6]))
		if length > len(packet) {
			return 0, false
		}
		return length, true
	default:
		return 0, false
	}
}
