//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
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

	"github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/tmux"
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

func tunnelAddress(t *testing.T, output string) string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(output), "\n")
	addr, err := netip.ParseAddr(strings.TrimSpace(lines[len(lines)-1]))
	if err != nil || !netip.MustParsePrefix("127.9.0.0/16").Contains(addr) {
		t.Fatalf("missing virtual address: %q", output)
	}
	return addr.String()
}
