package tun

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tun/packetqueue"
)

func ServeFlow(stream sshio.Stream, target netip.Addr, profile Protocol) {
	defer stream.Close()
	var request [3]byte
	if _, err := io.ReadFull(stream, request[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(request[1:])
	transports := profile.transports()
	if port == 0 {
		_, _ = stream.Write([]byte{1})
		return
	}
	address := netip.AddrPortFrom(target, port)
	switch {
	case request[0] == 't' && transports&ProtocolTCP != 0:
		ctx, cancel := context.WithTimeout(context.Background(), tcpConnectTimeout)
		defer cancel()
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", address.String())
		if err != nil {
			_, _ = stream.Write([]byte{1})
			return
		}
		if _, err := stream.Write([]byte{0}); err != nil {
			conn.Close()
			return
		}
		RelayTCPStream(conn, stream)
	case request[0] == 'u' && transports&ProtocolUDP != 0:
		socket, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(address))
		if err != nil {
			_, _ = stream.Write([]byte{1})
			return
		}
		defer socket.Close()
		if _, err := stream.Write([]byte{0}); err != nil {
			return
		}
		relayTunUDP(stream, socket, profile == ProtocolQUIC)
	default:
		_, _ = stream.Write([]byte{1})
	}
}

func RelayTCPStream(local net.Conn, stream interface {
	io.ReadWriter
	CloseWrite() error
}) {
	defer local.Close()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(stream, local)
		_ = stream.CloseWrite()
		close(done)
	}()
	_, _ = io.Copy(local, stream)
	_ = local.Close()
	<-done
}

func relayTunUDP(stream sshio.Stream, socket net.Conn, lowLatency bool) {
	datagrams := sshio.NewDatagram(stream)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer socket.Close()
		packet := make([]byte, maxUDPPacket)
		for {
			n, err := datagrams.ReadPacket(packet)
			if err != nil {
				return
			}
			if _, err := socket.Write(packet[:n]); err != nil {
				return
			}
		}
	}()
	if lowLatency {
		relayQueuedReplies(socket, datagrams)
	} else {
		packet := sshio.NewDatagramPacket(maxUDPPacket)
		for {
			n, err := socket.Read(packet.Payload())
			if err != nil {
				break
			}
			if err := datagrams.WritePacket(packet, n); err != nil {
				break
			}
		}
	}
	_ = socket.Close()
	_ = stream.Close()
	<-done
}

// Drain the UDP socket even while the SSH stream is blocked. Only complete
// datagrams waiting to start a write may be dropped.
func relayQueuedReplies(socket net.Conn, out *sshio.Datagram) {
	q := packetqueue.New[*packetqueue.Frame](16, true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(q.C)
		buf := make([]byte, maxUDPPacket)
		for {
			n, err := socket.Read(buf)
			if err != nil {
				return
			}
			packetqueue.Enqueue(q, buf[:n])
		}
	}()
	for e := range q.C {
		f := e.Value
		var err error
		if !e.Expired() {
			err = out.WritePacket(f.Packet, f.Size)
		}
		f.Release()
		if err != nil {
			break
		}
	}
	_ = socket.Close()
	<-done
}

type StreamDialer struct{ Mux *sshio.StreamMux }

func (d StreamDialer) DialTCP(ctx context.Context, target netip.AddrPort) (net.Conn, error) {
	return d.openTCP(ctx, target.Port())
}

func (d StreamDialer) DialUDP(ctx context.Context, target netip.AddrPort) (net.PacketConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, err := d.Mux.OpenStream()
	if err != nil {
		return nil, err
	}
	return newSSHUDPConn(stream, target), nil
}

func (d StreamDialer) openTCP(ctx context.Context, port uint16) (sshio.Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, err := d.Mux.OpenStream()
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = stream.SetDeadline(time.Now()) })
	if deadline, ok := ctx.Deadline(); ok {
		_ = stream.SetDeadline(deadline)
	}
	if err = ctx.Err(); err == nil {
		err = writeTCPRequest(stream, port)
	}
	if err == nil {
		err = readTunResult(stream)
	}
	stop()
	_ = stream.SetDeadline(time.Time{})
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = stream.Close()
		return nil, err
	}
	return stream, nil
}

func writeTCPRequest(stream sshio.Stream, port uint16) error {
	var request [3]byte
	request[0] = 't'
	binary.BigEndian.PutUint16(request[1:], port)
	_, err := stream.Write(request[:])
	return err
}

func readTunResult(stream sshio.Stream) error {
	var result [1]byte
	if _, err := io.ReadFull(stream, result[:]); err != nil {
		return err
	}
	if result[0] != 0 {
		return fmt.Errorf("remote tunnel connection failed")
	}
	return nil
}

type sshUDPConn struct {
	stream     sshio.Stream
	datagram   *sshio.Datagram
	target     netip.AddrPort
	readMu     sync.Mutex
	confirmed  bool
	writeMu    sync.Mutex
	started    bool
	writeFrame *sshio.DatagramPacket
}

func newSSHUDPConn(stream sshio.Stream, target netip.AddrPort) *sshUDPConn {
	return &sshUDPConn{stream: stream, datagram: sshio.NewDatagram(stream), target: target}
}

func (c *sshUDPConn) ReadFrom(p []byte) (int, net.Addr, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	if !c.confirmed {
		if err := readTunResult(c.stream); err != nil {
			return 0, nil, err
		}
		c.confirmed = true
	}
	n, err := c.datagram.ReadPacket(p)
	if err != nil {
		return 0, nil, err
	}
	return n, net.UDPAddrFromAddrPort(c.target), nil
}

func (c *sshUDPConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	return c.write(p, nil)
}

func (c *sshUDPConn) write(p []byte, owned *sshio.DatagramPacket) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	// Pipeline the target and first framed datagram in one mux write.
	// ReadFrom consumes the acknowledgement independently.
	if len(p) > maxUDPPacket {
		return 0, io.ErrShortBuffer
	}
	if !c.started {
		frame := make([]byte, 5+len(p))
		frame[0] = 'u'
		binary.BigEndian.PutUint16(frame[1:], c.target.Port())
		binary.BigEndian.PutUint16(frame[3:], uint16(len(p)))
		copy(frame[5:], p)
		if n, err := c.stream.Write(frame); err != nil {
			return 0, err
		} else if n != len(frame) {
			return 0, io.ErrShortWrite
		}
		c.started = true
		return len(p), nil
	}
	if owned != nil {
		if err := c.datagram.WritePacket(owned, len(p)); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	if c.writeFrame == nil || len(c.writeFrame.Payload()) < len(p) {
		size := max(len(p), 2048)
		c.writeFrame = sshio.NewDatagramPacket(size)
	}
	packet := c.writeFrame
	copy(packet.Payload(), p)
	if err := c.datagram.WritePacket(packet, len(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *sshUDPConn) Close() error { return c.stream.Close() }
func (c *sshUDPConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4zero, Port: 0}
}
func (c *sshUDPConn) SetDeadline(t time.Time) error     { return c.stream.SetDeadline(t) }
func (c *sshUDPConn) SetReadDeadline(t time.Time) error { return c.stream.SetReadDeadline(t) }
func (c *sshUDPConn) SetWriteDeadline(t time.Time) error {
	return c.stream.SetWriteDeadline(t)
}

var _ Dialer = StreamDialer{}
var _ net.PacketConn = (*sshUDPConn)(nil)
