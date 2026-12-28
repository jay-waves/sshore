//go:build integration

package tests_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"golang.org/x/crypto/ssh"
)

func TestSSHCommandStreams(t *testing.T) {
	binary := integrationClient(t)
	server := newSSHD(t, &ssh.ServerConfig{NoClientAuth: true}, nil)
	opts := server.options(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	argv := []string{"probe", "a b.txt", ""}
	done := make(chan error, 1)
	go func() {
		done <- server.serveExec("ssho dial --stdio", func(ch ssh.Channel, raw net.Conn) error {
			deadline, _ := ctx.Deadline()
			if err := raw.SetDeadline(deadline); err != nil {
				return err
			}
			if _, err := ch.Write([]byte{1}); err != nil {
				return err
			}
			hello := fmt.Sprintf(`{"protocol_version":%d}`, sshio.ControlProtocolVersion)
			if err := sshio.WriteControlFrame(ch, []byte(hello), 4096); err != nil {
				return err
			}
			body, err := sshio.ReadControlFrame(ch, 4096)
			if err != nil {
				return err
			}
			var request struct {
				Operation string
				Argv      []string
			}
			if err := json.Unmarshal(body, &request); err != nil {
				return err
			}
			if request.Operation != "exec" || !slices.Equal(request.Argv, argv) {
				return fmt.Errorf("unexpected exec request: %s", body)
			}
			if _, err := io.Copy(ch, ch); err != nil {
				return err
			}
			if _, err := io.WriteString(ch.Stderr(), "diagnostic"); err != nil {
				return err
			}
			_, err = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{23}))
			return err
		})
	}()
	args := append([]string{"sh", opts.Host}, opts.Args...)
	args = append(args, "--")
	cmd := exec.CommandContext(ctx, binary, append(args, argv...)...)
	const input = "redirected input\n"
	cmd.Stdin = strings.NewReader(input)
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	out, err := cmd.Output()
	server.Close()
	if serverErr := <-done; serverErr != nil {
		t.Fatalf("SSH session: %v, client: %v %s", serverErr, err, &diagnostic)
	}
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 23 || string(out) != input || diagnostic.String() != "diagnostic" {
		t.Fatalf("stdout %q, stderr %q, exit %v", out, &diagnostic, err)
	}
}

func TestTCPConcurrentExec(t *testing.T) {
	host := os.Getenv("SSHO_TEST_EXEC_HOST")
	if host == "" {
		t.Skip("set SSHO_TEST_EXEC_HOST to a trusted Linux SSH host")
	}
	peer, err := sshio.Dial(t.Context(), sshio.Options{Host: host, RequireKnownHost: true})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	service := os.Getenv("SSHO_TEST_EXEC_SERVICE")
	if service == "" {
		service = "ssho dial --stdio"
	}
	// OpenSSH delivers channel closure as EOF to the child's stdin.
	testConcurrentExec(t, peer, service, "echo $$; exec cat")
}

func testConcurrentExec(t *testing.T, peer *sshio.Client, service, cancelTarget string) {
	t.Helper()
	timer := time.AfterFunc(10*time.Second, func() { peer.Close() })
	defer timer.Stop()
	start := func(command string) *sshio.Process {
		t.Helper()
		p, err := peer.Start(service, os.Stderr)
		if err != nil {
			t.Fatal(err)
		}
		var hello [1]byte
		if _, err := io.ReadFull(p, hello[:]); err != nil || hello[0] != 1 {
			t.Fatalf("exec greeting %x: %v", hello, err)
		}
		if _, err := sshio.ReadControlFrame(p, 65536); err != nil {
			t.Fatal(err)
		}
		req := fmt.Sprintf(`{"protocol_version":%d,"operation":"exec","argv":[%q]}`, sshio.ControlProtocolVersion, command)
		if err := sshio.WriteControlFrame(p, []byte(req), 65536); err != nil {
			t.Fatal(err)
		}
		return p
	}
	finish := func(p *sshio.Process, want string, status int) {
		t.Helper()
		out, err := io.ReadAll(p)
		if err != nil || string(out) != want {
			t.Fatalf("stdout %q, want %q: %v", out, want, err)
		}
		var exit *ssh.ExitError
		if err := p.Wait(); !errors.As(err, &exit) || exit.ExitStatus() != status {
			t.Fatalf("want exit %d, got %v", status, err)
		}
	}
	slow := start("cat; printf done; exit 17")
	cancelled := start(cancelTarget)
	var pid int
	if _, err := fmt.Fscanln(cancelled, &pid); err != nil || pid <= 0 {
		t.Fatalf("cancel target PID %d: %v", pid, err)
	}
	if _, err := io.WriteString(slow, "input"); err != nil {
		t.Fatal(err)
	}
	_ = cancelled.CloseAndWait()
	// A command that ignores stdin must exit without waiting for client EOF.
	finish(start("printf fast; exit 23"), "fast", 23)
	if err := slow.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	finish(slow, "inputdone", 17)
	probe := fmt.Sprintf("while kill -0 %d 2>/dev/null; do sleep 0.05; done; exit 19", pid)
	finish(start(probe), "", 19)
}
