//go:build windows && amd64

package tun

import (
	"encoding/binary"
	"testing"
)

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
