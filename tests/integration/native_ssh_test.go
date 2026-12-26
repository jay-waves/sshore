//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func nativeSSHCommand(t *testing.T, ctx context.Context, worker string) (*exec.Cmd, net.Listener, *ssh.ServerConfig) {
	t.Helper()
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
	pin := fmt.Sprintf("%x", sha256.Sum256(host.PublicKey().Marshal()))
	cmd := exec.CommandContext(ctx, worker, "--ssh-host", "127.0.0.1", "--ssh-port", fmt.Sprint(listener.Addr().(*net.TCPAddr).Port),
		"--user", "test", "--auth", "password", "--secret-stdin", "--host-key-sha256", pin)
	t.Cleanup(func() { listener.Close() })
	return cmd, listener, config
}

func serveNativeSSH(listener net.Listener, config *ssh.ServerConfig, command string, handle func(ssh.Channel, net.Conn) error) error {
	raw, err := listener.Accept()
	if err != nil {
		return err
	}
	defer raw.Close()
	raw.SetDeadline(time.Now().Add(60 * time.Second))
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
	if !ok || req.Type != "exec" || !bytes.Equal(req.Payload, ssh.Marshal(struct{ Command string }{command})) {
		return fmt.Errorf("expected one-shot %s", command)
	}
	if err := req.Reply(true, nil); err != nil {
		return err
	}
	defer stream.Close()
	return handle(stream, raw)
}
