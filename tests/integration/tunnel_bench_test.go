//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"
)

func BenchmarkTunnelSSH(b *testing.B) {
	scenario, capture := "ebpf", "SSHO_TEST_EBPF_CAPTURE"
	protocols := []string{"tcp", "udp", "quic"}
	if runtime.GOOS == "windows" {
		scenario, capture = "forward", "SSHO_CAPTURE"
		protocols = []string{"tcp"}
	}
	if os.Getenv(capture) == "" || os.Getenv("SSHO_FORWARD") == "" {
		b.Skipf("set %s and SSHO_FORWARD", capture)
	}
	for _, protocol := range protocols {
		for _, size := range []int{64, 1200, 65507} {
			b.Run(fmt.Sprintf("%s/%d", protocol, size), func(b *testing.B) {
				runTunnelSSH(b, scenario, protocol, 2*time.Minute, func(address string, target *net.TCPListener, deadline time.Time) {
					benchmarkTunnel(b, protocol, size, address, target, deadline)
				})
			})
		}
	}
	for _, direction := range []string{"upload", "download"} {
		b.Run("bulk/"+direction, func(b *testing.B) {
			runTunnelSSH(b, scenario, "tcp", 2*time.Minute, func(address string, target *net.TCPListener, deadline time.Time) {
				benchmarkTunnel(b, direction, 1<<20, address, target, deadline)
			})
		})
	}
}

func benchmarkTunnel(b *testing.B, mode string, size int, address string, target *net.TCPListener, deadline time.Time) {
	check := func(err error) {
		if err != nil {
			b.Fatal(err)
		}
	}
	var udp *net.UDPConn
	network := "tcp4"
	if mode == "udp" || mode == "quic" {
		network = "udp4"
		addr := target.Addr().(*net.TCPAddr)
		var err error
		udp, err = net.ListenUDP("udp4", &net.UDPAddr{IP: addr.IP})
		check(err)
		defer udp.Close()
		host, _, err := net.SplitHostPort(address)
		check(err)
		address = net.JoinHostPort(host, fmt.Sprint(udp.LocalAddr().(*net.UDPAddr).Port))
		check(udp.SetDeadline(deadline))
	}
	client, err := net.DialTimeout(network, address, time.Second)
	check(err)
	defer client.Close()
	check(client.SetDeadline(deadline))
	var tcp *net.TCPConn
	if udp == nil {
		tcp, err = target.AcceptTCP()
		check(err)
		defer tcp.Close()
		check(tcp.SetDeadline(deadline))
	}
	payload := bytes.Repeat([]byte{0xa5}, size)
	buf := make([]byte, size+1)
	if tcp != nil {
		defer func() {
			check(client.(*net.TCPConn).CloseWrite())
			_, err = io.Copy(io.Discard, tcp)
			check(err)
			check(tcp.CloseWrite())
			_, err = io.Copy(io.Discard, client)
			check(err)
		}()
		if mode == "upload" || mode == "download" {
			src, dst := client, net.Conn(tcp)
			if mode == "download" {
				src, dst = dst, src
			}
			done := make(chan error, 1)
			go func() {
				for i := 0; i <= b.N; i++ {
					_, err := io.ReadFull(dst, buf[:size])
					if err == nil && !bytes.Equal(buf[:size], payload) {
						err = fmt.Errorf("corrupt bulk transfer")
					}
					done <- err
					if err != nil {
						return
					}
				}
			}()
			_, err = src.Write(payload)
			check(err)
			check(<-done)
			b.SetBytes(int64(size))
			b.ResetTimer()
			for range b.N {
				_, err = src.Write(payload)
				check(err)
				check(<-done)
			}
			b.StopTimer()
			return
		}
	}
	var source netip.AddrPort
	var sequence uint64
	roundTrip := func() {
		sequence++
		binary.BigEndian.PutUint64(payload, sequence)
		_, err := client.Write(payload)
		check(err)
		if udp != nil {
			check(udp.SetReadDeadline(time.Now().Add(5 * time.Second)))
			n, peer, err := udp.ReadFromUDPAddrPort(buf)
			check(err)
			if source.IsValid() && source != peer {
				b.Fatalf("UDP flow changed from %v to %v", source, peer)
			}
			source = peer
			if n != size {
				b.Fatalf("received %d bytes", n)
			}
			_, err = udp.WriteToUDPAddrPort(buf[:n], peer)
			check(err)
			check(client.SetReadDeadline(time.Now().Add(5 * time.Second)))
			n, err = client.Read(buf)
			check(err)
			if n != size {
				b.Fatalf("reply of %d bytes", n)
			}
		} else {
			_, err = io.ReadFull(tcp, buf[:size])
			check(err)
			_, err = tcp.Write(buf[:size])
			check(err)
			_, err = io.ReadFull(client, buf[:size])
			check(err)
		}
		if !bytes.Equal(buf[:size], payload) {
			b.Fatal("corrupt echo")
		}
	}
	roundTrip()
	samples := make([]time.Duration, b.N)
	b.SetBytes(int64(size * 2))
	b.ResetTimer()
	for i := range samples {
		start := time.Now()
		roundTrip()
		samples[i] = time.Since(start)
	}
	b.StopTimer()
	slices.Sort(samples)
	// A coarse Windows clock can put most loopback echoes in the same tick.
	if samples[(len(samples)-1)/2] == 0 {
		return
	}
	for _, p := range []int{50, 95, 99} {
		b.ReportMetric(float64(samples[(len(samples)*p-1)/100].Nanoseconds())/1000, fmt.Sprintf("p%d-us", p))
	}
}
