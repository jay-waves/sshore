//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/mnt"
	sftp "github.com/pkg/sftp/v2"
	sshfx "github.com/pkg/sftp/v2/encoding/ssh/filexfer"
	"golang.org/x/crypto/ssh"
)

type nativeReadHandler struct {
	overlapHandler
	missing  atomic.Int32
	document atomic.Int32
}

func (h *nativeReadHandler) LStat(ctx context.Context, req *sshfx.LStatPacket) (*sshfx.Attributes, error) {
	switch filepath.Base(req.Path) {
	case "missing":
		h.missing.Add(1)
	case "document":
		h.document.Add(1)
	}
	return h.ServerHandler.LStat(ctx, req)
}

func TestNativeMountPipeline(t *testing.T) {
	probe := os.Getenv("SSHO_SFTP_PROBE")
	if probe == "" {
		t.Skip("set SSHO_SFTP_PROBE to the ssho-sftp-probe executable")
	}
	root := t.TempDir()
	data := make([]byte, 10*mnt.SFTPDataLength+23)
	for i := range data {
		data[i] = byte(i / mnt.SFTPDataLength)
	}
	if err := os.WriteFile(filepath.Join(root, "document"), data, 0600); err != nil {
		t.Fatal(err)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, secret []byte) (*ssh.Permissions, error) {
		if !bytes.Equal(secret, []byte("test")) {
			return nil, fmt.Errorf("unexpected password")
		}
		return nil, nil
	}}
	config.AddHostKey(host)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handler := &nativeReadHandler{overlapHandler: overlapHandler{later: make(chan struct{})}}
	done := make(chan error, 1)
	go func() { done <- serveNativeProbe(listener, config, handler) }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pin := fmt.Sprintf("%x", sha256.Sum256(host.PublicKey().Marshal()))
	cmd := exec.CommandContext(ctx, probe, "--ssh-host", "127.0.0.1", "--ssh-port", fmt.Sprint(listener.Addr().(*net.TCPAddr).Port),
		"--user", "test", "--auth", "password", "--secret-stdin", "--host-key-sha256", pin,
		"--remote-root", mountTestRemotePath(root), "--mount-point", "probe")
	cmd.Stdin = strings.NewReader("test\n")
	output, err := cmd.CombinedOutput()
	listener.Close()
	serverErr := <-done
	if err != nil || (serverErr != nil && serverErr != io.EOF) {
		t.Fatalf("probe: %v, server: %v, output: %s", err, serverErr, output)
	}
	if handler.document.Load() != 0 || handler.missing.Load() != 1 {
		t.Fatalf("unexpected LSTAT requests after READDIR: document=%d, missing=%d",
			handler.document.Load(), handler.missing.Load())
	}
}

func serveNativeProbe(listener net.Listener, config *ssh.ServerConfig, handler *nativeReadHandler) error {
	raw, err := listener.Accept()
	if err != nil {
		return err
	}
	defer raw.Close()
	raw.SetDeadline(time.Now().Add(15 * time.Second))
	conn, channels, requests, err := ssh.NewServerConn(raw, config)
	if err != nil {
		return err
	}
	defer conn.Close()
	go ssh.DiscardRequests(requests)
	ch, ok := <-channels
	if !ok || ch.ChannelType() != "session" {
		return fmt.Errorf("expected SSH session")
	}
	stream, reqs, err := ch.Accept()
	if err != nil {
		return err
	}
	req, ok := <-reqs
	if !ok || req.Type != "subsystem" || !bytes.Equal(req.Payload, ssh.Marshal(struct{ Name string }{"sftp"})) {
		return fmt.Errorf("expected SFTP subsystem")
	}
	if err := req.Reply(true, nil); err != nil {
		return err
	}
	// The first read cannot complete until a later block reaches the server.

	server := sftp.Server{
		Handler: handler, Debug: io.Discard, ParallelReads: true,
		MaxDataLength: mnt.SFTPDataLength,
	}
	return server.Serve(stream)
}
