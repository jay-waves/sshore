//go:build integration && (linux || (windows && amd64))

package tests_test

import (
	"context"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/tun"
)

// Echo only inside the dialer. No process listens on the virtual port.
type tunnelEcho struct{}

func (tunnelEcho) DialTCP(context.Context, netip.AddrPort) (net.Conn, error) {
	a, b := net.Pipe()
	go func() { defer b.Close(); _, _ = io.Copy(b, b) }()
	return a, nil
}

type echoPacket struct{ *net.UDPConn }

func (e echoPacket) WriteTo(p []byte, _ net.Addr) (int, error) {
	return e.UDPConn.WriteTo(p, e.LocalAddr())
}

func (tunnelEcho) DialUDP(context.Context, netip.AddrPort) (net.PacketConn, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	return echoPacket{conn}, nil
}

func checkVirtualAddress(t *testing.T, reverse bool) {
	t.Helper()
	var network tun.Network
	defer network.Close()
	resource := tun.Resource{Host: "fixture", Reverse: reverse, Target: netip.MustParseAddr("192.0.2.10")}
	start := func(p tun.Protocol) *tun.Session {
		t.Helper()
		session, err := network.Start(t.Context(), resource, p, tunnelEcho{})
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	tcp := start(tun.ProtocolTCP)
	udp := start(tun.ProtocolUDP)
	if tcp.Addr() != udp.Addr() || !tun.IsVirtual(tcp.Addr()) {
		t.Fatalf("TCP %s, UDP %s", tcp.Addr(), udp.Addr())
	}
	if extra, err := network.Start(t.Context(), resource, tun.ProtocolTCP, tunnelEcho{}); err == nil {
		extra.Close()
		t.Fatal("accepted duplicate TCP mapping")
	}
	address := netip.AddrPortFrom(tcp.Addr(), 12345).String()
	check := func(proto string) {
		t.Helper()
		conn, err := net.DialTimeout(proto, address, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.WriteString(conn, proto); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(proto))
		if _, err := io.ReadFull(conn, got); err != nil || string(got) != proto {
			t.Fatalf("%s echo: %q, %v", proto, got, err)
		}
	}
	check("tcp4")
	check("udp4")
	// Unconnected UDP uses the sendmsg/recvmsg hooks. The source visible
	// to the caller must be the virtual address, never the relay socket.
	packet, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer packet.Close()
	_ = packet.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := packet.WriteTo([]byte("ping"), net.UDPAddrFromAddrPort(netip.MustParseAddrPort(address))); err != nil {
		t.Fatal(err)
	}
	var buf [16]byte
	n, from, err := packet.ReadFrom(buf[:])
	if err != nil || from.String() != address || string(buf[:n]) != "ping" {
		t.Fatalf("UDP reply from %v: %q (%v)", from, buf[:n], err)
	}
	tcp.Close()
	check("udp4")
	tcp = start(tun.ProtocolTCP)
	if tcp.Addr() != udp.Addr() {
		t.Fatal("lost shared address after restarting TCP")
	}
	// Replacing the capture filter must preserve established TCP translations.
	held, err := net.DialTimeout("tcp4", address, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	_ = held.SetDeadline(time.Now().Add(3 * time.Second))
	for _, want := range []string{"before", "after"} {
		if want == "after" {
			udp.Close()
		}
		if _, err := io.WriteString(held, want); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(want))
		if _, err := io.ReadFull(held, got); err != nil || string(got) != want {
			t.Fatalf("TCP %s UDP removal: %q, %v", want, got, err)
		}
	}
	held.Close()
	check("tcp4")
	quic := start(tun.ProtocolQUIC)
	check("udp4")
	tcp.Close()
	if extra, err := network.Start(t.Context(), resource, tun.ProtocolDNS, tunnelEcho{}); err == nil {
		extra.Close()
		t.Fatal("DNS took an occupied UDP route")
	}
	quic.Close()
	dns := start(tun.ProtocolDNS)
	address = netip.AddrPortFrom(dns.Addr(), 12345).String()
	check("tcp4")
	check("udp4")
	dns.Close()
	tcp = start(tun.ProtocolTCP)
	resource.Target = netip.MustParseAddr("192.0.2.11")
	other := start(tun.ProtocolUDP)
	if other.Addr() == tcp.Addr() {
		t.Fatal("different targets share an address")
	}
	resource.Host = "other"
	if start(tun.ProtocolUDP).Addr() == other.Addr() {
		t.Fatal("different hosts share an address")
	}
}
