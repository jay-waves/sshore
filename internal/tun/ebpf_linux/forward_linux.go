//go:build linux

package linux

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/bojieli/tunless"
	"github.com/bojieli/tunless/workload"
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

func tupleKey(ap netip.AddrPort, proto byte) []byte {
	key := make([]byte, 24)
	addr := ap.Addr().Unmap()
	if addr.Is4() {
		v := addr.As4()
		copy(key, v[:])
		key[18] = 2
	} else {
		v := addr.As16()
		copy(key, v[:])
		key[18] = 10
	}
	binary.BigEndian.PutUint16(key[16:18], ap.Port())
	key[19] = proto
	return key
}

func decodeOriginal(value []byte) (netip.AddrPort, tunless.ProcessInfo, error) {
	dst, pid, cgroupID, err := decodeOriginalRecord(value)
	if err != nil {
		return netip.AddrPort{}, tunless.ProcessInfo{}, err
	}
	path, _ := os.Readlink(filepath.Join("/proc", fmt.Sprint(pid), "exe"))
	// The cgroup is read here rather than resolved from cgroupID because the
	// BPF hook reports an inode and mapping it back to a path means scanning
	// the hierarchy, while /proc has the path already. A process that exited
	// between capture and lookup yields an empty identity, which is the honest
	// answer and still leaves the flow worth carrying.
	return dst, tunless.ProcessInfo{
		PID: pid, Path: path, CgroupID: cgroupID,
		Workload: workload.FromPID(pid),
	}, nil
}

func (b *Backend) lookup(ap netip.AddrPort, proto byte) (uint64, []byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.collection == nil {
		return 0, nil, net.ErrClosed
	}
	var cookie uint64
	key := tupleKey(ap, proto)
	if err := b.collection.Maps["tuple_map"].Lookup(key, &cookie); err != nil {
		if proto != 17 || !ap.Addr().Is6() {
			return 0, nil, err
		}
		// At the UDP6 sendmsg hook an unbound socket has its source port but
		// not yet its selected source address. The listener sees ::1 after
		// redirection, so retry the correlation key with an unspecified IP.
		key = tupleKey(netip.AddrPortFrom(netip.IPv6Unspecified(), ap.Port()), proto)
		if err = b.collection.Maps["tuple_map"].Lookup(key, &cookie); err != nil {
			return 0, nil, err
		}
	}
	value := make([]byte, 32)
	if err := b.collection.Maps["original_map"].Lookup(cookie, &value); err != nil {
		return 0, nil, err
	}
	return cookie, value, nil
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
		cookie, value, err := b.lookup(peer, 6)
		if err != nil {
			_ = conn.Close()
			continue
		}
		dst, process, err := decodeOriginal(value)
		if err != nil {
			_ = conn.Close()
			continue
		}
		b.mu.Lock()
		if b.collection != nil {
			_ = b.collection.Maps["tuple_map"].Delete(tupleKey(peer, 6))
			_ = b.collection.Maps["original_map"].Delete(cookie)
		}
		b.mu.Unlock()
		flow := tunless.Flow{Proto: tunless.TCP, OrigDst: dst, Process: process, Conn: conn}
		select {
		case b.flows <- flow:
		case <-ctx.Done():
			_ = conn.Close()
			return
		}
	}
}

func (b *Backend) readPackets(ctx context.Context, conn *net.UDPConn) {
	defer b.wg.Done()
	buf := make([]byte, 65535)
	for {
		n, peer, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			b.closeResources()
			return
		}
		cookie, value, err := b.lookup(peer, 17)
		if err != nil {
			continue
		}
		dst, process, err := decodeOriginal(value)
		if err != nil {
			continue
		}
		sessionKey := makeUDPSessionKey("udp6", peer, cookie)
		b.mu.Lock()
		port := b.sessions[sessionKey]
		fresh := port == nil
		if fresh {
			port = &packetPort{ctx: ctx, backend: b, conn: conn, peer: peer, cookie: cookie, sessionKey: sessionKey, in: make(chan tunless.Packet, 64), done: make(chan struct{})}
			b.sessions[sessionKey] = port
		}
		b.mu.Unlock()
		if fresh {
			flow := tunless.Flow{Proto: tunless.UDP, OrigDst: dst, Process: process, Packets: port}
			select {
			case b.flows <- flow:
			case <-ctx.Done():
				return
			}
		}
		packet := tunless.Packet{Dst: dst, Payload: append([]byte(nil), buf[:n]...)}
		select {
		case port.in <- packet:
		case <-ctx.Done():
			return
		case <-port.done:
			continue
		}
	}
}

func (b *Backend) readPackets4(ctx context.Context, conn *net.UDPConn) {
	defer b.wg.Done()
	raw, err := conn.SyscallConn()
	if err != nil {
		b.closeResources()
		return
	}
	var optionErr error
	if err = raw.Control(func(fd uintptr) { optionErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_PKTINFO, 1) }); err != nil || optionErr != nil {
		b.closeResources()
		return
	}
	buf, oob := make([]byte, 65535), make([]byte, 128)
	for {
		n, oobn, _, peer, err := conn.ReadMsgUDPAddrPort(buf, oob)
		if err != nil {
			b.closeResources()
			return
		}
		var relayKey uint32
		var relayIP netip.Addr
		messages, _ := unix.ParseSocketControlMessage(oob[:oobn])
		for _, message := range messages {
			if message.Header.Level == unix.IPPROTO_IP && message.Header.Type == unix.IP_PKTINFO && len(message.Data) >= 12 {
				relayKey = binary.LittleEndian.Uint32(message.Data[8:12])
				relayIP, _ = netip.AddrFromSlice(message.Data[8:12])
			}
		}
		// See the wildcard bind in listenSocketsCurrentNamespace: this socket
		// can be reached from off the machine, and a redirected datagram is
		// always delivered to the 127.x relay address BPF chose for its flow.
		if relayKey == 0 || !relayIP.IsLoopback() {
			continue
		}
		var cookie uint64
		value := make([]byte, 32)
		b.mu.Lock()
		if b.collection == nil {
			b.mu.Unlock()
			return
		}
		err = b.collection.Maps["udp_relay_map"].Lookup(relayKey, &cookie)
		if err == nil {
			err = b.collection.Maps["original_map"].Lookup(cookie, &value)
		}
		b.mu.Unlock()
		if err != nil {
			continue
		}
		dst, process, err := decodeOriginal(value)
		if err != nil {
			continue
		}
		sessionKey := makeUDPSessionKey("udp4", peer, cookie)
		b.mu.Lock()
		port := b.sessions[sessionKey]
		fresh := port == nil
		if fresh {
			port = &packetPort{ctx: ctx, backend: b, conn: conn, peer: peer, cookie: cookie, relay: relayIP, sessionKey: sessionKey, in: make(chan tunless.Packet, 64), done: make(chan struct{})}
			b.sessions[sessionKey] = port
		}
		b.mu.Unlock()
		if fresh {
			flow := tunless.Flow{Proto: tunless.UDP, OrigDst: dst, Process: process, Packets: port}
			select {
			case b.flows <- flow:
			case <-ctx.Done():
				return
			}
		}
		packet := tunless.Packet{Dst: dst, Payload: append([]byte(nil), buf[:n]...)}
		select {
		case port.in <- packet:
		case <-ctx.Done():
			return
		case <-port.done:
			continue
		}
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
	in         chan tunless.Packet
	done       chan struct{}
	once       sync.Once
}

func (p *packetPort) ReadPacket(ctx context.Context) (tunless.Packet, error) {
	select {
	case v := <-p.in:
		return v, nil
	case <-ctx.Done():
		return tunless.Packet{}, ctx.Err()
	case <-p.ctx.Done():
		return tunless.Packet{}, p.ctx.Err()
	case <-p.done:
		return tunless.Packet{}, net.ErrClosed
	}
}
func (p *packetPort) WritePacket(_ context.Context, v tunless.Packet) error {
	if err := v.Validate(); err != nil {
		return err
	}
	p.backend.mu.Lock()
	collection := p.backend.collection
	if collection == nil {
		p.backend.mu.Unlock()
		return net.ErrClosed
	}
	value := make([]byte, 32)
	if err := collection.Maps["original_map"].Lookup(p.cookie, &value); err != nil {
		p.backend.mu.Unlock()
		return err
	}
	err := validateUDPResponseRecord(value, v.Dst)
	p.backend.mu.Unlock()
	if err != nil {
		return err
	}
	if p.relay.Is4() {
		_, err := ipv4.NewPacketConn(p.conn).WriteTo(v.Payload, &ipv4.ControlMessage{Src: net.IP(p.relay.AsSlice())}, net.UDPAddrFromAddrPort(p.peer))
		return err
	}
	_, err = p.conn.WriteToUDPAddrPort(v.Payload, p.peer)
	return err
}
func (p *packetPort) Close() error {
	p.once.Do(func() {
		close(p.done)
		p.backend.mu.Lock()
		delete(p.backend.sessions, p.sessionKey)
		collection := p.backend.collection
		if collection != nil {
			value := make([]byte, 32)
			if err := collection.Maps["original_map"].Lookup(p.cookie, &value); err == nil {
				protocol, connected, decodeErr := decodeOriginalProtocol(value)
				if decodeErr == nil && protocol == originalProtocolUDP && !connected {
					// An unconnected socket may select a new destination only after its
					// userspace association has ended. Remove every correlation key before
					// the original record so a concurrent send can at worst be dropped,
					// never attached to the association that is closing.
					if p.relay.Is4() {
						relay := p.relay.As4()
						_ = collection.Maps["udp_relay_map"].Delete(binary.LittleEndian.Uint32(relay[:]))
					} else {
						_ = collection.Maps["tuple_map"].Delete(tupleKey(p.peer, originalProtocolUDP))
						unspecified := netip.AddrPortFrom(netip.IPv6Unspecified(), p.peer.Port())
						_ = collection.Maps["tuple_map"].Delete(tupleKey(unspecified, originalProtocolUDP))
					}
					_ = collection.Maps["original_map"].Delete(p.cookie)
				}
			}
		}
		// Connected UDP sockets cannot recreate their connect-hook state after a
		// transient SOCKS failure, so their marked records remain until LRU
		// reclamation and allow the next datagram to open a fresh association.
		p.backend.mu.Unlock()
	})
	return nil
}
