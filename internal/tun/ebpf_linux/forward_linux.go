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
func receiveUDP4(conn *net.UDPConn, deliver func(netip.AddrPort, netip.Addr, []byte)) error {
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
			deliver(peer, relay.Unmap(), msg.Buffers[0][:msg.N])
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
	_ = receiveUDP4(conn, func(peer netip.AddrPort, relay netip.Addr, payload []byte) {
		dst, cookie, err := b.resolve(relay, 0)
		if err == nil {
			b.deliverUDP(ctx, conn, makeUDPSessionKey("udp4", peer, cookie), relay, dst, payload)
		}
	})
	b.closeResources()
}

func (b *Backend) deliverUDP(ctx context.Context, conn *net.UDPConn, key udpSessionKey, relay netip.Addr, dst netip.AddrPort, payload []byte) {
	b.mu.Lock()
	port := b.sessions[key]
	fresh := port == nil
	if fresh {
		lowLatency := b.LowLatency != nil && b.LowLatency(dst.Addr())
		port = &packetPort{ctx: ctx, backend: b, conn: conn, peer: key.peer, cookie: key.cookie,
			relay: relay, sessionKey: key, in: packetqueue.New[Packet](128, lowLatency), done: make(chan struct{})}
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
	if len(port.in.C) < cap(port.in.C) {
		port.in.Offer(Packet{Dst: dst, Payload: append([]byte(nil), payload...)})
	}
}

type packetPort struct {
	ctx        context.Context
	backend    *Backend
	conn       *net.UDPConn
	peer       netip.AddrPort
	cookie     uint64
	relay      netip.Addr
	sessionKey udpSessionKey
	in         packetqueue.Queue[Packet]
	done       chan struct{}
	once       sync.Once
}

func (p *packetPort) ReadPacket(ctx context.Context) (Packet, error) {
	for {
		select {
		case e := <-p.in.C:
			if e.Expired() {
				continue
			}
			return e.Value, nil
		case <-ctx.Done():
			return Packet{}, ctx.Err()
		case <-p.ctx.Done():
			return Packet{}, p.ctx.Err()
		case <-p.done:
			return Packet{}, net.ErrClosed
		}
	}
}
func (p *packetPort) WritePacket(_ context.Context, v Packet) error {
	if err := v.Validate(); err != nil {
		return err
	}
	addr := v.Dst.Addr().Unmap()
	if !addr.Is4() {
		return syscall.EAFNOSUPPORT
	}
	p.backend.mu.Lock()
	if p.backend.handle == 0 {
		p.backend.mu.Unlock()
		return net.ErrClosed
	}
	ip := addr.As4()
	code := native.reply(p.backend.handle, p.cookie, &ip, v.Dst.Port())
	p.backend.mu.Unlock()
	if code != 0 {
		return syscall.Errno(code)
	}
	_, err := ipv4.NewPacketConn(p.conn).WriteTo(v.Payload, &ipv4.ControlMessage{Src: net.IP(p.relay.AsSlice())}, net.UDPAddrFromAddrPort(p.peer))
	return err
}
func (p *packetPort) Close() error {
	p.once.Do(func() {
		close(p.done)
		p.backend.mu.Lock()
		delete(p.backend.sessions, p.sessionKey)
		if p.backend.handle != 0 {
			relay := p.relay.As4()
			native.release(p.backend.handle, p.cookie, &relay)
		}
		p.backend.mu.Unlock()
	})
	return nil
}
