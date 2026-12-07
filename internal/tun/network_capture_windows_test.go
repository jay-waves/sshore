//go:build windows && amd64

package tun

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"testing"
	"time"
)

func TestWinDivertBatchLoopback(t *testing.T) {
	if os.Getenv("SSHO_TEST_WINDIVERT") != "1" {
		t.Skip("requires an elevated test executable beside the signed WinDivert runtime")
	}
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	sender, err := net.DialUDP("udp4", nil, listener.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	filter := fmt.Sprintf("outbound and loopback and ip and udp and udp.SrcPort == %d and udp.DstPort == %d",
		sender.LocalAddr().(*net.UDPAddr).Port, listener.LocalAddr().(*net.UDPAddr).Port)
	driver, err := openDivert(filter, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer driver.dispose()
	result := make(chan error, 1)
	go func() {
		defer close(driver.done)
		var packets [divertMaxPacketSize]byte
		var addresses [2]divertAddress
		size, count, err := driver.receiveBatch(packets[:], addresses[:])
		if err == nil && count != 1 {
			err = fmt.Errorf("captured %d packets, want 1", count)
		}
		if err == nil {
			err = driver.injectBatch(packets[:size], addresses[:count])
		}
		result <- err
	}()
	const payload = "ssho WinDivert smoke"
	if _, err := sender.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WinDivert did not capture the UDP packet")
	}
	if err := listener.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var reply [64]byte
	n, _, err := listener.ReadFromUDP(reply[:])
	if err != nil || string(reply[:n]) != payload {
		t.Fatalf("reinjected UDP payload %q: %v", reply[:n], err)
	}
}

func TestDivertPacketLength(t *testing.T) {
	tests := []struct {
		name   string
		packet []byte
		want   int
		ok     bool
	}{
		{name: "IPv4", packet: ipv4Packet(20, 20, 20), want: 20, ok: true},
		{name: "IPv4 options", packet: ipv4Packet(24, 36, 36), want: 36, ok: true},
		{name: "IPv6", packet: ipv6Packet(16, 56, 56), want: 56, ok: true},
		{name: "truncated IPv4", packet: ipv4Packet(20, 40, 20), ok: false},
		{name: "invalid IPv4 header length", packet: ipv4Packet(16, 20, 20), ok: false},
		{name: "truncated IPv6", packet: ipv6Packet(16, 56, 55), ok: false},
		{name: "unknown version", packet: []byte{0x50}, ok: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := divertPacketLength(test.packet)
			if got != test.want || ok != test.ok {
				t.Fatalf("divertPacketLength() = (%d, %t), want (%d, %t)", got, ok, test.want, test.ok)
			}
		})
	}
}

func ipv4Packet(headerLength, totalLength, actualLength int) []byte {
	packet := make([]byte, actualLength)
	packet[0] = 0x40 | byte(headerLength/4)
	binary.BigEndian.PutUint16(packet[2:4], uint16(totalLength))
	return packet
}

func ipv6Packet(payloadLength, totalLength, actualLength int) []byte {
	packet := make([]byte, actualLength)
	packet[0] = 0x60
	binary.BigEndian.PutUint16(packet[4:6], uint16(payloadLength))
	return packet
}
