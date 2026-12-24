//go:build integration

package tests_test

import (
	"context"
	"crypto/ed25519"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestPlainShellReuse(t *testing.T) {
	t.Run("same login", func(t *testing.T) { testPlainShell(t, false) })
	t.Run("server disconnected", func(t *testing.T) { testPlainShell(t, true) })
}
func testPlainShell(t *testing.T, disconnect bool) {
	binary := os.Getenv("SSHO_TEST_CLIENT")
	if binary == "" {
		t.Skip("set SSHO_TEST_CLIENT")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	dir := t.TempDir()
	known := filepath.Join(dir, "known_hosts")
	entry := append([]byte("["+host+"]:"+port+" "), ssh.MarshalAuthorizedKey(signer.PublicKey())...)
	if err := os.WriteFile(known, entry, 0600); err != nil {
		t.Fatal(err)
	}
	go func() {
		// Only a server disconnect permits a second login.
		probed := false
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			if !disconnect || probed {
				ln.Close()
			}
			server, channels, requests, err := ssh.NewServerConn(raw, config)
			if err != nil {
				raw.Close()
				return
			}
			go ssh.DiscardRequests(requests)
			if !probed {
				probed = servePlainProbe(channels, disconnect)
				if !probed {
					server.Close()
					return
				}
				if disconnect {
					server.Close()
					continue
				}
			}
			servePlainTerminal(channels)
			server.Close()
			return
		}
	}()
	cmd := exec.CommandContext(ctx, binary, "sh", "-tt", host, "-F", "none", "-p", port, "-l", "fixture", "-o", "UserKnownHostsFile="+known, "-o", "GlobalKnownHostsFile=none", "-o", "StrictHostKeyChecking=yes")
	cmd.Env = append(os.Environ(), "SSHO_HOME="+dir, "SSHO_ID=")
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 37 || !strings.Contains(string(out), "plain-ok") {
		t.Fatalf("fallback: %v %s", err, out)
	}
}

func servePlainProbe(channels <-chan ssh.NewChannel, disconnect bool) bool {
	open, ok := <-channels
	if !ok {
		return false
	}
	ch, reqs, err := open.Accept()
	if err != nil {
		return false
	}
	defer ch.Close()
	req, ok := <-reqs
	var execReq struct{ Command string }
	if !ok || req.Type != "exec" || ssh.Unmarshal(req.Payload, &execReq) != nil || execReq.Command != "ssho dial --stdio" {
		return false
	}
	req.Reply(true, nil)
	if !disconnect {
		ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{127}))
	}
	return true
}

func servePlainTerminal(channels <-chan ssh.NewChannel) {
	open, ok := <-channels
	if !ok {
		return
	}
	ch, reqs, err := open.Accept()
	if err != nil {
		return
	}
	defer ch.Close()
	for _, want := range []string{"pty-req", "shell"} {
		req, ok := <-reqs
		if !ok || req.Type != want {
			return
		}
		req.Reply(true, nil)
	}
	ch.Write([]byte("plain-ok"))
	ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{37}))
}
