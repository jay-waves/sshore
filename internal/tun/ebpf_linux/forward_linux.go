//go:build linux

package linux

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"

	"github.com/jay-waves/sshore/internal/tun/packetqueue"
)

func listenSockets(address, namespace string) (net.Listener, *net.UDPConn, error) {
	port, err := parseRedirectListenPort(address)
	if err != nil {
		return nil, nil, err
	}
	if err := loadNative(); err != nil {
		return nil, nil, err
	}
	var fds [2]int32
	if code := native.listenPair(namespace, port, &fds); code != 0 {
		return nil, nil, fmt.Errorf("open Linux tunnel listeners: %w", syscall.Errno(code))
	}
	// net.FileListener and net.FilePacketConn duplicate the descriptors.
	tcp := os.NewFile(uintptr(fds[0]), "tunnel-tcp")
	udp := os.NewFile(uintptr(fds[1]), "tunnel-udp")
	defer tcp.Close()
	defer udp.Close()
	ln, err := net.FileListener(tcp)
	if err != nil {
		return nil, nil, err
	}
	socket, err := net.FilePacketConn(udp)
	if err != nil {
		ln.Close()
		return nil, nil, err
	}
	return ln, socket.(*net.UDPConn), nil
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

func (b *Backend) readPackets4(ctx context.Context, conn *net.UDPConn) {
	defer b.wg.Done()
	socket := &udpSocket{backend: b}
	_ = socket.receive(conn, func(batch []receivedUDP) {
		b.mu.Lock()
		if b.handle == 0 {
			b.mu.Unlock()
			return
		}
		native.routeUDP(b.handle, batch[0].udpInput, uintptr(len(batch)))
		b.mu.Unlock()
		for len(batch) > 0 {
			first := batch[0]
			if first.cookie != 0 {
				b.deliverUDP(ctx, socket, first.udpSessionKey, batch[:first.run])
			}
			batch = batch[first.run:]
		}
	})
	b.closeResources()
}

func (b *Backend) deliverUDP(ctx context.Context, sender *udpSocket, key udpSessionKey, run []receivedUDP) {
	b.mu.Lock()
	if port := b.sessions[key]; port != nil {
		b.mu.Unlock()
		port.enqueue(run)
		return
	}
	dst := netip.AddrPortFrom(netip.AddrFrom4(key.ip), key.port)
	lowLatency := b.LowLatency != nil && b.LowLatency(dst.Addr())
	port := &packetPort{sender: sender, req: udpReply{Route: key}, in: packetqueue.New[*packetqueue.Frame](128, lowLatency)}
	b.sessions[key] = port
	b.mu.Unlock()
	port.enqueue(run)
	select {
	case b.flows <- Flow{Proto: DestinationUDP, OrigDst: dst, Packets: port}:
	case <-ctx.Done():
		port.Close()
	}
}

type udpSocket struct {
	backend *Backend
	raw     syscall.RawConn
	batch   packetqueue.Batch[udpSessionKey]
}

func (s *udpSocket) send(batch []*udpReply) error {
	b := s.backend
	return s.raw.Write(func(fd uintptr) bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.handle == 0 {
			// The fd is closing. Let the poller report the close.
			return false
		}
		n := native.sendUDP(b.handle, fd, &batch[0], uintptr(len(batch)))
		batch = batch[n:]
		return len(batch) == 0
	})
}

type packetPort struct {
	sender *udpSocket
	req    udpReply
	in     packetqueue.Queue[*packetqueue.Frame]
	once   sync.Once
}

func (p *packetPort) Input() <-chan packetqueue.Entry[*packetqueue.Frame] { return p.in.C }
func (p *packetPort) Reply(payload []byte) error {
	return p.sender.batch.Write(&p.req, payload, p.sender.send)
}
func (p *packetPort) Close() error {
	p.once.Do(func() {
		b := p.sender.backend
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.sessions, p.req.Route)
		if b.handle != 0 {
			native.releaseUDP(b.handle, &p.req.Route.udpBinding)
		}
	})
	return nil
}
