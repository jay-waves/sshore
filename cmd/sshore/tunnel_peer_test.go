package main

import (
	"strings"
	"testing"
)

func TestTunnelSources(t *testing.T) {
	for _, test := range []struct{ input, host, ip, protocol string }{
		{"work", "work", "127.0.0.1", "tcp"},
		{"work:192.168.1.10:dns", "work", "192.168.1.10", "dns"},
		{"local:192.168.1.10:quic", "local", "192.168.1.10", "quic"},
		{"work:udp", "work", "127.0.0.1", "udp"},
		{"user@work:172.16.0.2", "user@work", "172.16.0.2", "tcp"},
		{"work:192.168.1.10:tcp", "work", "192.168.1.10", "tcp"},
		{"local:192.168.1.10:udp", "local", "192.168.1.10", "udp"},
	} {
		host, ip, protocol, err := splitTunnelSource(test.input)
		if err != nil || host != test.host || ip.String() != test.ip || protocol != test.protocol {
			t.Errorf("%s: %q %s %s, %v", test.input, host, ip, protocol, err)
		}
	}
}

func TestTunnelPeerAddress(t *testing.T) {
	for _, test := range []struct {
		name, input, want, wantError string
	}{
		{name: "IPv4", input: "192.0.2.10", want: "192.0.2.10"},
		{name: "IPv4 mapped", input: "::ffff:192.0.2.10", want: "192.0.2.10"},
		{name: "IPv6 is identified", input: "2001:db8::10", wantError: "IPv6 SSH peers are not supported"},
		{name: "loopback rejected", input: "127.0.0.1", wantError: "usable IPv4 address"},
		{name: "invalid rejected", input: "not-an-address", wantError: "usable IPv4 address"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := tunnelPeerAddress(test.input)
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("tunnelPeerAddress(%q) error = %v, want substring %q", test.input, err, test.wantError)
				}
				return
			}
			if err != nil || got.String() != test.want {
				t.Fatalf("tunnelPeerAddress(%q) = %s, %v; want %s", test.input, got, err, test.want)
			}
		})
	}
}
