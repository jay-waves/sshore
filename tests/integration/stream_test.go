//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	sftp "github.com/jay-waves/sshore/tests/internal/mountfixture"
	"github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tmux"
	"github.com/jay-waves/sshore/internal/tun"
)

func streamPair(t *testing.T) (*ssh.StreamMux, *ssh.StreamMux) {
	t.Helper()
	a, b := net.Pipe()
	open := func(conn net.Conn, initiator bool) *ssh.StreamMux {
		t.Cleanup(func() { conn.Close() })
		mux, err := ssh.NewTunnelMux(conn, initiator)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { mux.Close() })
		return mux
	}
	return open(a, true), open(b, false)
}

func TestRejectedMountClosesDataStream(t *testing.T) {
	for _, tc := range []struct {
		name     string
		compress bool
		reply    string
	}{
		{"agent denies the mount", false, `{"type":"error","error":"denied"}`},
		{"agent omits requested compression", true, `{"type":"mount_ready"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, stream := net.Pipe()
			defer client.Close()
			defer stream.Close()
			result := make(chan error, 1)
			go func() {
				_, _, err := sftp.OpenData(client, false, nil, tc.compress)
				result <- err
			}()
			stream.SetDeadline(time.Now().Add(5 * time.Second))
			request, err := ssh.ReadControlFrame(stream, 65536)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(request, &fields); err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(request, []byte("protocol_version")) || fields["type"] != "mount" {
				t.Fatalf("mount handshake repeated release negotiation: %s", request)
			}
			if err := ssh.WriteControlFrame(stream, []byte(tc.reply), 65536); err != nil {
				t.Fatal(err)
			}
			if err := <-result; err == nil {
				t.Fatal("rejected mount succeeded")
			}
			if _, err := stream.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("peer expected EOF after rejection, got %v", err)
			}
		})
	}
}

func TestShortDatagramBufferEndsStream(t *testing.T) {
	client, server := streamPair(t)
	sender, err := client.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := server.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	if err := ssh.NewDatagram(sender).WritePacket(ssh.NewDatagramPacket(2), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := ssh.NewDatagram(receiver).ReadPacket(make([]byte, 1)); !errors.Is(err, io.ErrShortBuffer) {
		t.Fatalf("expected short buffer, got %v", err)
	}
	receiver.Close()
	sender.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := sender.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("sender expected EOF, got %v", err)
	}
}

func tunnelAddress(t *testing.T, output string) string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(output), "\n")
	addr, err := netip.ParseAddr(strings.TrimSpace(lines[len(lines)-1]))
	if err != nil || !netip.MustParsePrefix("127.9.0.0/16").Contains(addr) {
		t.Fatalf("missing virtual address: %q", output)
	}
	return addr.String()
}

func TestTunnelFirstDatagramPrecedesAcknowledgement(t *testing.T) {
	client, server := streamPair(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, err := (tun.StreamDialer{Mux: client}).DialUDP(ctx, netip.MustParseAddrPort("127.0.0.1:53"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	// The peer has not yet accepted the stream, so an ACK cannot have arrived.
	if _, err := conn.WriteTo([]byte("query"), nil); err != nil {
		t.Fatal(err)
	}
	stream, err := server.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	stream.SetDeadline(deadline)
	frame := make([]byte, 10)
	if _, err := io.ReadFull(stream, frame); err != nil || string(frame) != "u\x00\x35\x00\x05query" {
		t.Fatalf("opening frame %x: %v", frame, err)
	}
	// Reusing the opening packet must not resend the target or stale bytes.
	for _, payload := range []string{"", "next"} {
		if _, err := conn.WriteTo([]byte(payload), nil); err != nil {
			t.Fatal(err)
		}
		n, err := ssh.NewDatagram(stream).ReadPacket(frame)
		if err != nil || string(frame[:n]) != payload {
			t.Fatalf("following datagram %q: %v", frame[:n], err)
		}
	}
	if _, err := stream.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.ReadFrom(frame); err == nil {
		t.Fatal("ignored rejection")
	}
}

func TestTunnelDNSAllowsTCPFallbackOnSamePort(t *testing.T) {
	// A non-default loopback address catches relays that silently dial localhost.
	tcp, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 2)})
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	target := tcp.Addr().(*net.TCPAddr).AddrPort()
	udp, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(target))
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	deadline := time.Now().Add(5 * time.Second)
	tcp.SetDeadline(deadline)
	udp.SetDeadline(deadline)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	client, server := streamPair(t)
	dialer := tun.StreamDialer{Mux: client}
	go func() {
		for {
			stream, err := server.AcceptStream()
			if err != nil {
				return
			}
			go tun.ServeFlow(stream, target.Addr(), tun.ProtocolDNS)
		}
	}()
	datagrams, err := dialer.DialUDP(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer datagrams.Close()
	datagrams.SetDeadline(deadline)
	if _, err := datagrams.WriteTo([]byte("query"), nil); err != nil {
		t.Fatal(err)
	}
	var buf [32]byte
	n, peer, err := udp.ReadFromUDP(buf[:])
	if err != nil || string(buf[:n]) != "query" {
		t.Fatalf("UDP query %q: %v", buf[:n], err)
	}
	if _, err := udp.WriteToUDP([]byte("truncated"), peer); err != nil {
		t.Fatal(err)
	}
	n, _, err = datagrams.ReadFrom(buf[:])
	if err != nil || string(buf[:n]) != "truncated" {
		t.Fatalf("UDP response %q: %v", buf[:n], err)
	}
	// The application decides to retry over TCP while the UDP flow stays open.
	stream, err := dialer.DialTCP(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	stream.SetDeadline(deadline)
	service, err := tcp.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	service.SetDeadline(deadline)
	if _, err := io.WriteString(service, "answer"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(stream, buf[:6]); err != nil || string(buf[:6]) != "answer" {
		t.Fatalf("TCP response %q: %v", buf[:6], err)
	}
}

func TestServiceProtocol(t *testing.T) {
	binary := integrationClient(t)
	t.Setenv("SSHO_HOME", filepath.Join(t.TempDir(), "isolated"))
	for _, peer := range []uint32{0, ssh.ControlProtocolVersion, ssh.ControlProtocolVersion + 1} {
		request, _ := json.Marshal(struct {
			Operation string `json:"operation"`
			Protocol  uint32 `json:"protocol_version,omitempty"`
		}{"daemon-endpoint", peer})
		var stdin bytes.Buffer
		if err := ssh.WriteControlFrame(&stdin, request, 4096); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), binary, "service")
		cmd.Stdin = &stdin
		output, runErr := cmd.Output()
		if len(output) == 0 || output[0] != 1 {
			t.Fatalf("no greeting: %v", runErr)
		}
		frames := bytes.NewReader(output[1:])
		var reply struct {
			Type     string `json:"type"`
			Protocol uint32 `json:"protocol_version"`
		}
		read := func() {
			t.Helper()
			body, err := ssh.ReadControlFrame(frames, 4096)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(body, &reply); err != nil {
				t.Fatal(err)
			}
		}
		read()
		if reply.Protocol != ssh.ControlProtocolVersion {
			t.Fatalf("bad greeting: %+v", reply)
		}
		read()
		if peer == ssh.ControlProtocolVersion {
			if runErr != nil || reply.Type != "" {
				t.Fatalf("matching protocol rejected: %v", runErr)
			}
		} else if runErr == nil || reply.Type != "fatal" {
			t.Fatalf("dispatched protocol %d", peer)
		}
	}
}

func TestShellStartupExpiresWithoutAttachment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var manager tmux.Manager
		s, err := manager.Create(tmux.SessionConfig{StartTimeout: 30 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		time.Sleep(29 * time.Second)
		select {
		case <-s.Done():
			t.Fatal("expired before startup deadline")
		default:
		}
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-s.Done():
		default:
			t.Fatal("unused shell did not expire")
		}
	})
}
