//go:build integration

package tests_test

import (
	"context"
	"os"
	"os/exec"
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
	server := newSSHD(t, &ssh.ServerConfig{NoClientAuth: true}, nil)
	opts := server.options(t)
	go func() {
		conn, err := server.accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if !servePlainProbe(conn.channels, disconnect) {
			return
		}
		if disconnect {
			conn.Close()
			conn, err = server.accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
		server.Close()
		servePlainTerminal(conn.channels)
		// Let the client consume exit-status and close the transport.
		conn.Wait()
	}()
	args := append([]string{"sh", "-tt", opts.Host}, opts.Args...)
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), "SSHO_HOME="+opts.Directory, "SSHO_ID=")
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
