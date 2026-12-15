package tun

import (
	"context"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/jay-waves/sshore/internal/tun/packetqueue"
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

// Each direction owns one writer. No per-datagram address conversions or
// intermediate relay buffer are needed for a connected tunnel association.
func (s *Session) relayUDP(target netip.AddrPort, in <-chan packetqueue.Entry[*packetqueue.Frame], reply func([]byte) error) {
	ctx, cancel := context.WithTimeout(s.ctx, tcpConnectTimeout)
	remote, err := s.dialer.DialUDP(ctx, target)
	cancel()
	if err != nil {
		return
	}
	ctx, stop := context.WithCancel(s.ctx)
	defer stop()
	defer remote.Close()
	wake := context.AfterFunc(ctx, func() { _ = remote.Close() })
	defer wake()
	idle := time.AfterFunc(udpIdleLimit, stop)
	defer idle.Stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer stop()
		addr := net.UDPAddrFromAddrPort(target)
		for {
			select {
			case <-ctx.Done():
				return
			case e := <-in:
				f := e.Value
				if e.Expired() {
					f.Release()
					continue
				}
				_ = remote.SetWriteDeadline(time.Now().Add(tcpConnectTimeout))
				var err error
				data := f.Packet.Payload()[:f.Size]
				if ssh, ok := remote.(*sshUDPConn); ok {
					_, err = ssh.write(data, f.Packet)
				} else {
					_, err = remote.WriteTo(data, addr)
				}
				f.Release()
				if err != nil {
					return
				}
				idle.Reset(udpIdleLimit)
			}
		}
	}()
	defer func() { stop(); <-done }()
	buf := udpRelayBuffers.Get().([]byte)
	defer udpRelayBuffers.Put(buf)
	for {
		n, _, err := remote.ReadFrom(buf)
		if err != nil || reply(buf[:n]) != nil {
			return
		}
		idle.Reset(udpIdleLimit)
	}
}
