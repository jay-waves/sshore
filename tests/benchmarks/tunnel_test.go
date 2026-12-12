package benchmarks

import (
	"bytes"
	"fmt"
	"net"
	"testing"
	"time"

	ssh "github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tun"
	"github.com/jay-waves/sshore/internal/tun/packetqueue"
)

// Run with go run ./scripts go test ./tests/benchmarks -bench Tunnel -benchtime=100x.
// Exercise the production flow handshake, mux and UDP socket on loopback.
// Sizes above the path MTU test framing, not deployable QUIC packet sizes.
func BenchmarkTunnelDatagram(b *testing.B) {
	for _, size := range []int{1200, 1452, 4096, 32768, 65507} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			service, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				b.Fatal(err)
			}
			defer service.Close()
			dest := service.LocalAddr().(*net.UDPAddr).AddrPort()
			a, z := net.Pipe()
			client, err := ssh.NewStreamMux(a, true)
			if err != nil {
				b.Fatal(err)
			}
			defer client.Close()
			server, err := ssh.NewStreamMux(z, false)
			if err != nil {
				b.Fatal(err)
			}
			defer server.Close()
			conn, err := (tun.StreamDialer{Mux: client}).DialUDP(b.Context(), dest)
			if err != nil {
				b.Fatal(err)
			}
			defer conn.Close()
			stream, err := server.AcceptStream()
			if err != nil {
				b.Fatal(err)
			}
			go tun.ServeFlow(stream, dest.Addr(), tun.ProtocolQUIC)
			payload := bytes.Repeat([]byte{0xa5}, size)
			buf := make([]byte, 65507)
			b.SetBytes(int64(size))
			for b.Loop() {
				deadline := time.Now().Add(3 * time.Second)
				service.SetDeadline(deadline)
				conn.SetDeadline(deadline)
				payload[0]++
				if _, err := conn.WriteTo(payload, nil); err != nil {
					b.Fatal(err)
				}
				n, peer, err := service.ReadFromUDP(buf)
				if err != nil || !bytes.Equal(buf[:n], payload) {
					b.Fatalf("request %d bytes: %v", n, err)
				}
				if _, err = service.WriteToUDP(buf[:n], peer); err != nil {
					b.Fatal(err)
				}
				n, _, err = conn.ReadFrom(buf)
				if err != nil || !bytes.Equal(buf[:n], payload) {
					b.Fatalf("reply %d bytes: %v", n, err)
				}
			}
		})
	}
}

// Simulate a stalled stream writer, then check that the next burst can proceed.
func BenchmarkTunnelQueue(b *testing.B) {
	for _, stall := range []time.Duration{0, 2 * packetqueue.MaxDelay} {
		b.Run(stall.String(), func(b *testing.B) {
			q := packetqueue.New[int](32, true)
			var dropped, expired int
			for b.Loop() {
				for i := range 64 {
					if !q.Offer(i) {
						dropped++
					}
				}
				time.Sleep(stall)
				for len(q.C) > 0 {
					if (<-q.C).Expired() {
						expired++
					}
				}
				if !q.Offer(65) || (<-q.C).Value != 65 {
					b.Fatal("queue failed to recover")
				}
			}
			b.ReportMetric(float64(dropped)/float64(b.N), "full/burst")
			b.ReportMetric(float64(expired)/float64(b.N), "expired/burst")
		})
	}
}
