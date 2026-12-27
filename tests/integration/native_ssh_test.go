//go:build integration && (linux || windows)

package tests_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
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

func TestNativeMountKeys(t *testing.T) {
	probe := os.Getenv("SSHO_MOUNT_PROBE")
	if probe == "" {
		t.Skip("set SSHO_MOUNT_PROBE")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd, listener, server := nativeSSHCommand(t, ctx, probe)
	for i, arg := range cmd.Args {
		if arg == "password" {
			cmd.Args[i] = "publickey"
		}
	}
	server.PasswordCallback = nil
	// The build tree may be on a volume without Windows ACL support.
	if runtime.GOOS == "windows" {
		cache, err := os.UserCacheDir()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMP", cache)
	}
	var identities []string
	var trusted ssh.PublicKey
	for i := range 2 {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewSignerFromKey(key)
		if err != nil {
			t.Fatal(err)
		}
		trusted = signer.PublicKey()
		pass := []byte("test passphrase")
		block, err := ssh.MarshalPrivateKeyWithPassphrase(key, "", pass)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), fmt.Sprintf("key%d", i))
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0600); err != nil {
			t.Fatal(err)
		}
		setSSHFileMode(t, path, 0600)
		raw, err := sshio.NativeIdentity(path, pass)
		if err != nil {
			t.Fatal(err)
		}
		identities = append(identities, base64.StdEncoding.EncodeToString(raw))
	}
	server.PublicKeyCallback = func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if !bytes.Equal(key.Marshal(), trusted.Marshal()) {
			return nil, fmt.Errorf("wrong identity")
		}
		return nil, nil
	}
	cmd.Args = append(cmd.Args, "--host-key-algorithms", "ssh-ed25519", "--managed", "--remote-root", "~", "--mount-point", "cancel")
	cmd.Stdin = strings.NewReader(strings.Join(identities, " ") + "\ncancel\n")
	done := make(chan error, 1)
	root := mountTestRemotePath(t.TempDir())
	go func() {
		var err error
		for range identities {
			err = serveNativeProbe(ctx, filepath.Join(filepath.Dir(probe), "ssho-export"+filepath.Ext(probe)), listener, server, &nativeReadHandler{home: root})
			if err == nil {
				break
			}
		}
		done <- err
	}()
	output, err := cmd.CombinedOutput()
	listener.Close()
	if serverErr := <-done; err == nil || serverErr != nil || !bytes.Contains(output, []byte("prepare ")) {
		t.Fatalf("key authentication: worker %v server %v: %s", err, serverErr, output)
	}
}
