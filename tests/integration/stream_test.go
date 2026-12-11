//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/mnt/sftp"
	"github.com/jay-waves/sshore/internal/ssh"
)

func streamPair(t *testing.T) (*ssh.StreamMux, *ssh.StreamMux) {
	t.Helper()
	a, b := net.Pipe()
	open := func(conn net.Conn, initiator bool) *ssh.StreamMux {
		t.Cleanup(func() { conn.Close() })
		mux, err := ssh.NewStreamMux(conn, initiator)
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
			if bytes.Contains(request, []byte("software_version")) || fields["type"] != "mount" {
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
