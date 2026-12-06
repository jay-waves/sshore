package tun

import (
	"context"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"
)

const (
	tcpConnectTimeout = 5 * time.Second
	tcpHalfCloseLimit = 60 * time.Second
	udpIdleLimit      = time.Minute
	maxUDPPacket      = 65507
)

var tcpRelayBuffers = sync.Pool{New: func() any { return make([]byte, 32<<10) }}
var udpRelayBuffers = sync.Pool{New: func() any { return make([]byte, maxUDPPacket) }}

func (s *Session) relayTCP(origin net.Conn, target netip.AddrPort) {
	ctx, cancel := context.WithTimeout(s.ctx, tcpConnectTimeout)
	remote, err := s.dialer.DialTCP(ctx, target)
	cancel()
	if err != nil {
		_ = origin.Close()
		return
	}
	defer remote.Close()
	defer origin.Close()
	pipeTCP(s.ctx, origin, remote)
}

func pipeTCP(ctx context.Context, origin, remote net.Conn) {
	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = remote.Close()
			}()
			_ = origin.Close()
			<-done
		})
	}
	stop := context.AfterFunc(ctx, closeBoth)
	defer stop()
	defer closeBoth()

	copyTo := func(dst, src net.Conn) {
		buffer := tcpRelayBuffers.Get().([]byte)
		_, err := io.CopyBuffer(dst, src, buffer)
		tcpRelayBuffers.Put(buffer)
		if err != nil {
			closeBoth()
			return
		}
		if half, ok := src.(interface{ CloseRead() error }); ok {
			_ = half.CloseRead()
		}
		if half, ok := dst.(interface{ CloseWrite() error }); ok {
			if err := half.CloseWrite(); err != nil {
				closeBoth()
				return
			}
		} else {
			closeBoth()
			return
		}
		_ = dst.SetReadDeadline(time.Now().Add(tcpHalfCloseLimit))
	}

	done := make(chan struct{})
	go func() {
		copyTo(remote, origin)
		close(done)
	}()
	copyTo(origin, remote)
	<-done
}

func (s *Session) relayUDP(origin net.PacketConn, target netip.AddrPort) {
	ctx, cancel := context.WithTimeout(s.ctx, tcpConnectTimeout)
	remote, err := s.dialer.DialUDP(ctx, target)
	cancel()
	if err != nil {
		_ = origin.Close()
		return
	}
	defer remote.Close()
	defer origin.Close()
	pipeUDP(s.ctx, origin, remote, net.UDPAddrFromAddrPort(target))
}

func pipeUDP(ctx context.Context, origin, remote net.PacketConn, target net.Addr) {
	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			go remote.Close()
			_ = origin.Close()
		})
	}
	stop := context.AfterFunc(ctx, closeBoth)
	defer stop()
	defer closeBoth()

	idle := time.AfterFunc(udpIdleLimit, closeBoth)
	defer idle.Stop()
	resetIdle := func() { idle.Reset(udpIdleLimit) }

	copyPackets := func(dst, src net.PacketConn, to net.Addr) {
		buffer := udpRelayBuffers.Get().([]byte)
		defer udpRelayBuffers.Put(buffer)
		for {
			n, _, err := src.ReadFrom(buffer)
			if err != nil {
				closeBoth()
				return
			}
			resetIdle()
			_ = dst.SetWriteDeadline(time.Now().Add(udpIdleLimit))
			if _, err := dst.WriteTo(buffer[:n], to); err != nil {
				closeBoth()
				return
			}
		}
	}

	done := make(chan struct{})
	go func() {
		copyPackets(remote, origin, target)
		close(done)
	}()
	// The TUN endpoint is connected to the original client. The address
	// returned by the SSH side identifies the imported host.
	copyPackets(origin, remote, nil)
	<-done
}
