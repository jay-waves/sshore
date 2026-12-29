//go:build integration

package tests_test

import (
	"bytes"
	"crypto/mldsa"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"golang.org/x/crypto/ssh"
)

// testSSHD speaks SSH on loopback. Only the test handler implements commands.
type testSSHD struct {
	*net.TCPListener
	*ssh.ServerConfig
	host   ssh.PublicKey
	writes *atomic.Uint32
}

func newHostSigner(t testing.TB) ssh.Signer {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func newSSHD(t testing.TB, config *ssh.ServerConfig, signer ssh.Signer) *testSSHD {
	t.Helper()
	if signer == nil {
		signer = newHostSigner(t)
	}
	config.Config = sshio.TransportSuite()
	config.PublicKeyAuthAlgorithms = []string{ssh.KeyAlgoMLDSA65}
	config.AddHostKey(signer)
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return &testSSHD{TCPListener: ln, ServerConfig: config, host: signer.PublicKey()}
}

func (s *testSSHD) serveLogin() {
	conn, err := s.accept()
	if err == nil {
		defer conn.Close()
		conn.Wait()
	}
}

func (s *testSSHD) options(t *testing.T) sshio.Options {
	t.Helper()
	return s.trust(t, "", s.host)
}

func (s *testSSHD) trust(t *testing.T, marker string, trusted ssh.PublicKey) sshio.Options {
	t.Helper()
	dir := t.TempDir()
	_, port, _ := net.SplitHostPort(s.Addr().String())
	known := filepath.Join(dir, "known_hosts")
	entry := append([]byte(marker+"[127.0.0.1]:"+port+" "), ssh.MarshalAuthorizedKey(trusted)...)
	if err := os.WriteFile(known, entry, 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-F", "none", "-p", port, "-o", "StrictHostKeyChecking=yes", "-o", "UserKnownHostsFile=" + known, "-o", "GlobalKnownHostsFile=none"}
	return sshio.Options{Host: "test@127.0.0.1", Args: args, Directory: dir, Environment: os.Environ()}
}

type sshLogin struct {
	*ssh.ServerConn
	raw      net.Conn
	channels <-chan ssh.NewChannel
}

func (s *testSSHD) accept() (*sshLogin, error) {
	raw, err := s.Accept()
	if err != nil {
		return nil, err
	}
	raw.SetDeadline(time.Now().Add(time.Minute))
	if s.writes != nil {
		raw = sshReplyCounter{raw, s.writes}
	}
	conn, channels, requests, err := ssh.NewServerConn(raw, s.ServerConfig)
	if err != nil {
		raw.Close()
		return nil, err
	}
	go ssh.DiscardRequests(requests)
	return &sshLogin{conn, raw, channels}, nil
}

// serveExec accepts one session and checks the exact command before dispatch.
func (s *testSSHD) serveExec(command string, handle func(ssh.Channel, net.Conn) error) error {
	conn, err := s.accept()
	if err != nil {
		return err
	}
	defer conn.Close()
	ch, ok := <-conn.channels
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
	return handle(stream, conn.raw)
}

type sshReplyCounter struct {
	net.Conn
	writes *atomic.Uint32
}

func (c sshReplyCounter) Write(p []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(p)
}
