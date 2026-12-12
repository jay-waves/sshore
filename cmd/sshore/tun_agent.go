package main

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
	"github.com/jay-waves/sshore/internal/tun"
)

func serveTunAgent(c *stdioPipe, peer peerRecord, target netip.Addr, protocol string) error {
	mux, err := sshio.NewStreamMux(c, false)
	if err != nil {
		return err
	}
	defer mux.Close()
	release := beginIncomingTask(peer, func() { _ = mux.Close() })
	defer release()
	control, err := mux.AcceptStream()
	if err != nil {
		return err
	}
	if err := writeMessage(control, message{Type: "resource_ready", SoftwareVersion: version}); err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(io.Discard, control)
		_ = mux.Close()
	}()
	var workers sync.WaitGroup
	for {
		stream, err := mux.AcceptStream()
		if err != nil {
			workers.Wait()
			return nil
		}
		workers.Go(func() { serveTunFlow(stream, target, protocol) })
	}
}

func serveTunFlow(stream sshio.Stream, target netip.Addr, protocol string) {
	defer stream.Close()
	var request [3]byte
	if _, err := io.ReadFull(stream, request[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(request[1:])
	if port == 0 || request[0] != protocol[0] {
		_, _ = stream.Write([]byte{1})
		return
	}
	address := netip.AddrPortFrom(target, port)
	switch request[0] {
	case 't':
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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
		relayTCPStream(conn, stream)
	case 'u':
		socket, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(address))
		if err != nil {
			_, _ = stream.Write([]byte{1})
			return
		}
		defer socket.Close()
		if _, err := stream.Write([]byte{0}); err != nil {
			return
		}
		relayTunUDP(stream, socket)
	}
}

func relayTCPStream(local net.Conn, stream interface {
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

func writeResourceReady(c net.Conn) error {
	return writeMessage(c, message{Type: "resource_ready", SoftwareVersion: version})
}

func relayRoute(a, b io.ReadWriteCloser) {
	copied := make(chan struct{}, 2)
	copyStream := func(dst, src io.ReadWriteCloser) {
		_, _ = io.Copy(dst, src)
		copied <- struct{}{}
	}
	go copyStream(a, b)
	go copyStream(b, a)
	<-copied
	closed := make(chan struct{})
	go func() {
		_ = b.Close()
		close(closed)
	}()
	_ = a.Close()
	<-closed
	<-copied
}

func relayTunUDP(stream sshio.Stream, socket net.Conn) {
	datagrams := sshio.NewDatagram(stream)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer socket.Close()
		packet := make([]byte, 65507)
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
	packet := sshio.NewDatagramPacket(65507)
	for {
		n, err := socket.Read(packet.Payload())
		if err != nil {
			break
		}
		if err := datagrams.WritePacket(packet, n); err != nil {
			break
		}
	}
	_ = socket.Close()
	_ = stream.Close()
	<-done
}

type tunAgent struct {
	process *sshio.Process
	mux     *sshio.StreamMux
	control sshio.Stream
}

func openTunAgent(ctx context.Context, config tunConfig, service *resourceService, env []string) (*tunAgent, error) {
	auth := service.auth
	peer := service.peerTask("tunnel")
	connection := remoteService(sshio.Options{
		Host: config.Host, Args: config.SSH, Environment: env, Directory: service.directory,
	}, remoteServiceRequest{Operation: "tun-agent", TunnelTarget: config.Target, Protocol: config.Protocol, Peer: &peer, onHost: service.observePeer})
	connection.Confirm, connection.Secret = auth.callbacks()
	process, err := sshio.Start(ctx, withSSHDiagnostics(connection, service.logWriter(), auth), service.logWriter())
	if err != nil {
		return nil, err
	}
	mux, err := sshio.NewStreamMux(process, true)
	if err != nil {
		process.CloseAndWait()
		return nil, err
	}
	control, err := mux.OpenStream()
	if err != nil {
		mux.Close()
		process.CloseAndWait()
		return nil, err
	}
	reply, err := readMessage(control)
	if err == nil {
		err = peerError(reply, "tunnel agent")
	}
	if err == nil && reply.Type != "resource_ready" {
		err = fmt.Errorf("unexpected network setup response: %s", reply.Type)
	}
	if err != nil {
		mux.Close()
		process.CloseAndWait()
		return nil, err
	}
	return &tunAgent{process: process, mux: mux, control: control}, nil
}

type tunDialer struct{ mux *sshio.StreamMux }

func (d tunDialer) DialTCP(ctx context.Context, target netip.AddrPort) (net.Conn, error) {
	stream, err := d.open(ctx, 't', target.Port())
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func (d tunDialer) DialUDP(ctx context.Context, target netip.AddrPort) (net.PacketConn, error) {
	stream, err := d.open(ctx, 'u', target.Port())
	if err != nil {
		return nil, err
	}
	return newSSHUDPConn(stream, target), nil
}

func (d tunDialer) open(ctx context.Context, protocol byte, port uint16) (sshio.Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, err := d.mux.OpenStream()
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = stream.SetDeadline(time.Now()) })
	if deadline, ok := ctx.Deadline(); ok {
		_ = stream.SetDeadline(deadline)
	}
	if err = ctx.Err(); err == nil {
		err = writeTunTarget(stream, protocol, port)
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

func writeTunTarget(stream sshio.Stream, protocol byte, port uint16) error {
	var request [3]byte
	request[0] = protocol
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
	writeMu    sync.Mutex
	writeFrame *sshio.DatagramPacket
}

func newSSHUDPConn(stream sshio.Stream, target netip.AddrPort) *sshUDPConn {
	return &sshUDPConn{stream: stream, datagram: sshio.NewDatagram(stream), target: target}
}

func (c *sshUDPConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, err := c.datagram.ReadPacket(p)
	if err != nil {
		return 0, nil, err
	}
	return n, net.UDPAddrFromAddrPort(c.target), nil
}

func (c *sshUDPConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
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

var _ tun.Dialer = tunDialer{}
var _ net.PacketConn = (*sshUDPConn)(nil)
