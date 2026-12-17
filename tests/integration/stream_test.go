//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	sftp "github.com/jay-waves/sshore/tests/internal/mountfixture"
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
