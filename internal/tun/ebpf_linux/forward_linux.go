//go:build linux

package linux

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"sync"
	"syscall"

	"github.com/jay-waves/sshore/internal/tun/packetqueue"
	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
)

func listenSockets(address, networkNamespace string) (uint16, []net.Listener, []*net.UDPConn, error) {
	if networkNamespace == "" {
		return listenSocketsCurrentNamespace(address)
	}
	type result struct {
		port      uint16
		listeners []net.Listener
		udp       []*net.UDPConn
		err       error
	}
	completed := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		unlock := true
		defer func() {
			if unlock {
				runtime.UnlockOSThread()
			}
		}()
		current, err := os.Open("/proc/self/ns/net")
		if err != nil {
			completed <- result{err: fmt.Errorf("open current network namespace: %w", err)}
			return
		}
		defer current.Close()
		target, err := os.Open(networkNamespace)
		if err != nil {
			completed <- result{err: fmt.Errorf("open target network namespace: %w", err)}
			return
		}
		defer target.Close()
		if err = unix.Setns(int(target.Fd()), unix.CLONE_NEWNET); err != nil {
			completed <- result{err: fmt.Errorf("enter target network namespace: %w", err)}
			return
		}
		port, listeners, udp, listenErr := listenSocketsCurrentNamespace(address)
		if restoreErr := unix.Setns(int(current.Fd()), unix.CLONE_NEWNET); restoreErr != nil {
			for _, listener := range listeners {
				_ = listener.Close()
			}
			for _, socket := range udp {
				_ = socket.Close()
			}
			// Returning from a goroutine that remains locked terminates this OS
			// thread. Never release a thread whose network namespace could not be
			// restored back into the Go scheduler's shared pool.
			unlock = false
			completed <- result{err: fmt.Errorf("restore host network namespace: %w", restoreErr)}
			return
		}
		completed <- result{port: port, listeners: listeners, udp: udp, err: listenErr}
	}()
	created := <-completed
	return created.port, created.listeners, created.udp, created.err
}

func listenSocketsCurrentNamespace(address string) (uint16, []net.Listener, []*net.UDPConn, error) {
	port, err := parseRedirectListenPort(address)
	if err != nil {
		return 0, nil, nil, err
	}
	v4, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", fmt.Sprint(port)))
	if err != nil {
		return 0, nil, nil, err
	}
	actual := v4.Addr().(*net.TCPAddr).AddrPort().Port()
	// The IPv4 redirect socket is the one thing here that cannot be pinned to a
	// single address. Each captured UDP association is redirected to its own
	// 127.x.y.z relay address, derived from the socket cookie, and that address
	// is how a datagram is correlated back to the flow that sent it. Receiving
	// across all of 127.0.0.0/8 means binding the wildcard; a socket bound to
	// one address only ever sees datagrams addressed to that one.
	//
	// What that opens is a port reachable from the network, so the receive path
	// checks that a datagram was delivered to a loopback address before doing
	// anything with it. Correlation would refuse a foreign one anyway — every
	// key in the relay map is a 127.x address — but an invariant this load
	// bearing is worth stating where it is relied on.
	u4, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: int(actual)})
	if err != nil {
		_ = v4.Close()
		return 0, nil, nil, err
	}
	return actual, []net.Listener{v4}, []*net.UDPConn{u4}, nil
}

func (b *Backend) accept(ctx context.Context, ln net.Listener) {
	defer b.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			b.closeResources()
			return
		}
		peer := conn.RemoteAddr().(*net.TCPAddr).AddrPort()
		dst, _, err := b.resolve(peer.Addr(), peer.Port())
		if err != nil {
			conn.Close()
			continue
		}
		flow := Flow{Proto: DestinationTCP, OrigDst: dst, Conn: conn}
		select {
		case b.flows <- flow:
		case <-ctx.Done():
			_ = conn.Close()
			return
		}
	}
}

// Read only datagrams already available. Increase the batch on bursts without
// making an isolated packet wait for more traffic or allocating 4 MiB at startup.
type receivedUDP struct {
	peer    netip.AddrPort
	relay   netip.Addr
	payload []byte
}

func receiveUDP4(conn *net.UDPConn, deliver func([]receivedUDP)) error {
	var packets [64]receivedUDP
	// SO_RCVBUF is capped by the host. This is a ceiling, not a reservation.
	_ = conn.SetReadBuffer(4 << 20)
	socket := ipv4.NewPacketConn(conn)
	if err := socket.SetControlMessage(ipv4.FlagDst, true); err != nil {
		return err
	}
	buffers := make([]ipv4.Message, 0, 64)
	size := 4
	for {
		for len(buffers) < size {
			buffers = append(buffers, ipv4.Message{
				Buffers: [][]byte{make([]byte, 65535)},
				OOB:     ipv4.NewControlMessage(ipv4.FlagDst),
			})
		}
		n, err := socket.ReadBatch(buffers[:size], 0)
		if err != nil {
			return err
		}
		batch := packets[:0]
		for _, msg := range buffers[:n] {
			if msg.Flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
				continue
			}
			// The wildcard socket also receives external traffic. Check the
			// destination of every message independently before map lookup.
			var cm ipv4.ControlMessage
			if cm.Parse(msg.OOB[:msg.NN]) != nil {
				continue
			}
			relay, ok := netip.AddrFromSlice(cm.Dst)
			if !ok || !relay.IsLoopback() {
				continue
			}
			peer := msg.Addr.(*net.UDPAddr).AddrPort()
			batch = append(batch, receivedUDP{peer, relay.Unmap(), msg.Buffers[0][:msg.N]})
		}
		if len(batch) > 0 {
			deliver(batch)
		}
		if n == size {
			size = min(size*2, cap(buffers))
		} else if n <= size/4 {
			size = max(size/2, 4)
		}
	}
}

func (b *Backend) readPackets4(ctx context.Context, conn *net.UDPConn) {
	defer b.wg.Done()
	sender := &udpSender{backend: b, socket: ipv4.NewPacketConn(conn)}
	var routes [64]route
	_ = receiveUDP4(conn, func(batch []receivedUDP) {
		for i, m := range batch {
			routes[i].ip = m.relay.As4()
		}
		b.mu.Lock()
		if b.handle == 0 {
			b.mu.Unlock()
			return
		}
		native.batch(b.handle, &routes[0], uintptr(len(batch)))
		b.mu.Unlock()
		for i, m := range batch {
			r := routes[i]
			if r.cookie == 0 {
				continue
			}
			dst := netip.AddrPortFrom(netip.AddrFrom4(r.ip), r.port)
			b.deliverUDP(ctx, sender, makeUDPSessionKey("udp4", m.peer, r.cookie), m.relay, dst, m.payload)
		}
	})
	b.closeResources()
}

func (b *Backend) deliverUDP(ctx context.Context, sender *udpSender, key udpSessionKey, relay netip.Addr, dst netip.AddrPort, payload []byte) {
	b.mu.Lock()
	port := b.sessions[key]
	fresh := port == nil
	if fresh {
		lowLatency := b.LowLatency != nil && b.LowLatency(dst.Addr())
		port = &packetPort{backend: b, sender: sender, sessionKey: key, relay: relay.As4(),
			expected: route{cookie: key.cookie, ip: dst.Addr().As4(), port: dst.Port()},
			in:       packetqueue.New[*packetqueue.Frame](128, lowLatency)}
		port.req.Value = port
		port.msg = ipv4.Message{Addr: net.UDPAddrFromAddrPort(key.peer),
			OOB: (&ipv4.ControlMessage{Src: net.IP(relay.AsSlice())}).Marshal(), Buffers: make([][]byte, 1)}
		b.sessions[key] = port
	}
	b.mu.Unlock()
	if fresh {
		flow := Flow{Proto: DestinationUDP, OrigDst: dst, Packets: port}
		select {
		case b.flows <- flow:
		case <-ctx.Done():
			return
		}
	}
	if port.expected.ip == dst.Addr().As4() && port.expected.port == dst.Port() {
		packetqueue.Enqueue(port.in, payload)
	}
}

type udpSender struct {
	backend  *Backend
	socket   *ipv4.PacketConn
	batch    packetqueue.Batch[*packetPort]
	messages [64]ipv4.Message
	checks   [64]reply
}

// Validate at the point of sending. A queued reply from an evicted socket
// must never be injected for a new occupant of the same relay address.
func (s *udpSender) send(reqs []*packetqueue.Request[*packetPort]) {
	for i, r := range reqs {
		s.checks[i] = reply{expected: r.Value.expected, relay: r.Value.relay}
	}
	b := s.backend
	b.mu.Lock()
	if b.handle == 0 {
		b.mu.Unlock()
		for _, r := range reqs {
			r.Err = net.ErrClosed
		}
		return
	}
	native.reply(b.handle, &s.checks[0], uintptr(len(reqs)))
	b.mu.Unlock()
	var accepted [64]*packetqueue.Request[*packetPort]
	msgs := s.messages[:0]
	for i, r := range reqs {
		if code := s.checks[i].code; code != 0 {
			r.Err = syscall.Errno(code)
			continue
		}
		accepted[len(msgs)] = r
		msgs = append(msgs, r.Value.msg)
	}
	defer clear(msgs)
	reqs = accepted[:len(msgs)]
	for len(msgs) > 0 {
		n, err := s.socket.WriteBatch(msgs, 0)
		if n > 0 {
			msgs = msgs[n:]
			reqs = reqs[n:]
			continue
		}
		if err == nil {
			err = syscall.EIO
		}
		reqs[0].Err = err
		msgs = msgs[1:]
		reqs = reqs[1:]
	}
}

type packetPort struct {
	backend    *Backend
	sender     *udpSender
	sessionKey udpSessionKey
	relay      [4]byte
	expected   route
	req        packetqueue.Request[*packetPort]
	msg        ipv4.Message
	in         packetqueue.Queue[*packetqueue.Frame]
	once       sync.Once
}

func (p *packetPort) Input() <-chan packetqueue.Entry[*packetqueue.Frame] { return p.in.C }
func (p *packetPort) Reply(payload []byte) error {
	p.msg.Buffers[0] = payload
	err := p.sender.batch.Write(&p.req, p.sender.send)
	p.msg.Buffers[0] = nil
	return err
}
func (p *packetPort) Close() error {
	p.once.Do(func() {
		p.backend.mu.Lock()
		delete(p.backend.sessions, p.sessionKey)
		if p.backend.handle != 0 {
			native.release(p.backend.handle, p.sessionKey.cookie, &p.relay)
		}
		p.backend.mu.Unlock()
	})
	return nil
}
