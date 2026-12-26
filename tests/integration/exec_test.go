//go:build integration

package tests_test

import (
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"golang.org/x/crypto/ssh"
)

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
