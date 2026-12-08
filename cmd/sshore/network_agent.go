package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/ssh"
)

func serveNetworkAgent(c *stdioPipe, peer *peerRecord) error {
	mux, err := ssh.NewStreamMux(c, false)
	if err != nil {
		return err
	}
	defer mux.Close()
	if peer != nil {
		release := beginIncomingTask(*peer, func() { _ = mux.Close() })
		defer release()
	}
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
		workers.Go(func() { serveNetworkFlow(stream) })
	}
}

func serveNetworkFlow(stream ssh.Stream) {
	defer stream.Close()
	var request [3]byte
	if _, err := io.ReadFull(stream, request[:]); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(request[1:])
	if port == 0 || request[0] != 't' && request[0] != 'u' {
		_, _ = stream.Write([]byte{1})
		return
	}
	address := net.JoinHostPort("127.0.0.1", fmt.Sprint(port))
	switch request[0] {
	case 't':
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", address)
		if err != nil {
			_, _ = stream.Write([]byte{1})
			return
		}
		if _, err := stream.Write([]byte{0}); err != nil {
			conn.Close()
			return
		}
		relayNetworkTCP(conn, stream)
	case 'u':
		remote, err := net.ResolveUDPAddr("udp4", address)
		if err != nil {
			_, _ = stream.Write([]byte{1})
			return
		}
		socket, err := net.DialUDP("udp4", nil, remote)
		if err != nil {
			_, _ = stream.Write([]byte{1})
			return
		}
		defer socket.Close()
		if _, err := stream.Write([]byte{0}); err != nil {
			return
		}
		relayNetworkUDP(stream, socket)
	}
}

func relayNetworkTCP(local net.Conn, stream ssh.Stream) {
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

func relayNetworkUDP(stream ssh.Stream, socket net.Conn) {
	datagrams := ssh.NewDatagram(stream)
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
	packet := ssh.NewDatagramPacket(65507)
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
