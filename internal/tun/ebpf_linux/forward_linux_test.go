//go:build integration && linux

package linux

import (
	"bytes"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/tun/packetqueue"
	"golang.org/x/net/ipv4"
)

func TestUDPBatchPreservesRelayAndDatagramBoundaries(t *testing.T) {
	receiver, err := net.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.Close()
	if err := ipv4.NewPacketConn(receiver).SetControlMessage(ipv4.FlagDst, true); err != nil {
		t.Fatal(err)
	}
	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	peer := sender.LocalAddr().(*net.UDPAddr).AddrPort()
	port := receiver.LocalAddr().(*net.UDPAddr).AddrPort().Port()
	relay := func(i int) netip.Addr {
		return netip.AddrFrom4([4]byte{127, 0, 0, byte(2 + i%2)})
	}
	// Queue both destinations before reading so one batch contains multiple relays.
	payloads := [][]byte{nil, bytes.Repeat([]byte{0x5a}, 65507)}
	for i := range 32 {
		payloads = append(payloads, []byte{byte(i)})
	}
	for i, payload := range payloads {
		if _, err := sender.WriteToUDPAddrPort(payload, netip.AddrPortFrom(relay(i), port)); err != nil {
			t.Fatal(err)
		}
	}
	receiver.SetReadDeadline(time.Now().Add(3 * time.Second))
	received := 0
	err = receiveUDP4(receiver, func(batch []receivedUDP) {
		for _, m := range batch {
			from, dst, data := m.peer, m.relay, m.payload
			if from != peer || dst != relay(received) || !bytes.Equal(data, payloads[received]) {
				t.Fatalf("packet %d from %s to %s, length %d", received, from, dst, len(data))
			}
			received++
			if received == len(payloads) {
				receiver.Close()
			}
		}
	})
	if !errors.Is(err, net.ErrClosed) || received != len(payloads) {
		t.Fatalf("received %d packets before exit: %v", received, err)
	}
}

func TestFullUDPAssociationDoesNotBlockAnotherSocket(t *testing.T) {
	peer := netip.MustParseAddrPort("127.0.0.1:1234")
	first := udpSessionKey{peer, udpBinding{cookie: 1, port: 53}}
	second := udpSessionKey{peer, udpBinding{cookie: 2, port: 53}}
	// Reconnecting the same socket changes its target while the old stream drains.
	reconnected := first
	reconnected.port = 5353
	b := Backend{sessions: map[udpSessionKey]*packetPort{
		first:       {in: packetqueue.New[*packetqueue.Frame](1, false)},
		second:      {in: packetqueue.New[*packetqueue.Frame](1, false)},
		reconnected: {in: packetqueue.New[*packetqueue.Frame](1, false)},
	}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := []byte{0}
		for i, key := range []udpSessionKey{first, first, second, reconnected} {
			buf[0] = byte(i)
			b.deliverUDP(t.Context(), nil, key, []receivedUDP{{payload: buf}})
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stalled UDP socket blocked its peer")
	}
	for key, want := range map[udpSessionKey]byte{first: 0, second: 2, reconnected: 3} {
		select {
		case p := <-b.sessions[key].in.C:
			if !bytes.Equal(p.Value.Packet.Payload()[:p.Value.Size], []byte{want}) {
				t.Fatalf("cookie %d: payload %v", key.cookie, p.Value.Packet.Payload()[:p.Value.Size])
			}
		default:
			t.Fatalf("cookie %d lost its first packet", key.cookie)
		}
	}
}

func TestIdleUDPBatchReaderStopsOnClose(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sender, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	if _, err := sender.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	got := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- receiveUDP4(conn, func([]receivedUDP) { got <- struct{}{} })
	}()
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("single packet waited for a full batch")
	}
	conn.Close()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reader did not exit after socket close")
	}
}
