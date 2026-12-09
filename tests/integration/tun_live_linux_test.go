//go:build integration && linux

package tests_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/tun"
)

type reverseSmokeDialer map[netip.Addr]string

func (d reverseSmokeDialer) DialTCP(ctx context.Context, target netip.AddrPort) (net.Conn, error) {
	address := d[target.Addr()]
	if address == "" {
		return nil, fmt.Errorf("no smoke target for %s", target)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp4", address)
}

func (reverseSmokeDialer) DialUDP(context.Context, netip.AddrPort) (net.PacketConn, error) {
	return nil, errors.New("UDP is not part of this smoke check")
}

func TestLiveLinuxReverseEBPFRedirect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			_, _ = conn.Write([]byte("reverse-ok"))
			_ = conn.Close()
		}
	}()
	dialer := reverseSmokeDialer{netip.MustParseAddr(tun.ReverseAddress): listener.Addr().String()}
	var network tun.Network
	session, err := network.StartReverse(ctx, tun.ProtocolTCP, dialer)
	if err != nil {
		t.Fatal(err)
	}
	defer network.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	command := exec.CommandContext(ctx, "/bin/busybox", "nc", "-w", "5", net.JoinHostPort(tun.ReverseAddress, strconv.Itoa(port)))
	output, err := command.Output()
	if err != nil || strings.TrimSpace(string(output)) != "reverse-ok" {
		t.Fatalf("reverse route returned %q: %v", output, err)
	}
	session.Close()
}
