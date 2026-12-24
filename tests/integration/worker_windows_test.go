//go:build integration

package tests_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"encoding/pem"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	sshio "github.com/jay-waves/sshore/internal/ssh"
	"golang.org/x/crypto/ssh"
)

// Run the frontend under CorePTY without treating the harness as a parent shell.
func runFrontend(encoded string) {
	var args []string
	if err := json.Unmarshal([]byte(encoded), &args); err != nil {
		panic(err)
	}
	os.Unsetenv("SSHO_TEST_FRONTEND")
	os.Unsetenv("SSHO_ID")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if cmd.ProcessState == nil {
			panic(err)
		}
		os.Exit(cmd.ProcessState.ExitCode())
	}
}

type fixtureTerminal struct {
	*io.PipeReader
	io.Writer
	session *ssh.Session
	client  *ssh.Client
	done    chan struct{}
	err     error
	once    sync.Once
}

func startFixtureTerminal(t *testing.T, ctx context.Context, cmd *exec.Cmd, cols int) *fixtureTerminal {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	keys := t.TempDir()
	for _, name := range []string{"ssho_host", "ssho_client"} {
		_, key, err := ed25519.GenerateKey(nil)
		check(err)
		block, err := ssh.MarshalPrivateKey(key, "")
		check(err)
		signer, err := ssh.NewSignerFromKey(key)
		check(err)
		check(os.WriteFile(filepath.Join(keys, name), pem.EncodeToMemory(block), 0600))
		check(os.WriteFile(filepath.Join(keys, name+".pub"), ssh.MarshalAuthorizedKey(signer.PublicKey()), 0600))
	}
	helper, err := os.Executable()
	check(err)
	args, err := json.Marshal(append([]string{cmd.Path}, cmd.Args[1:]...))
	check(err)
	r, w := io.Pipe()
	f := &fixtureTerminal{PipeReader: r, done: make(chan struct{})}
	worker := filepath.Join(filepath.Dir(os.Getenv("SSHO_TEST_WINDOWS_CLIENT")), "ssho-pty.exe")
	env := append(cmd.Environ(), "SHELL="+helper, "SSHO_TEST_FRONTEND="+string(args))
	f.client, err = sshio.DialPTY(worker, keys, env, os.Stderr)
	check(err)
	t.Cleanup(func() { f.client.Close() })
	f.session, err = f.client.NewSession()
	check(err)
	check(f.session.Setenv("SSHO_ID", "10000001"))
	if home := os.Getenv("SSHO_HOME"); home != "" {
		check(f.session.Setenv("SSHO_HOME", home))
	}
	if cmd.Dir != "" {
		check(f.session.Setenv("SSHO_DIRECTORY", cmd.Dir))
	}
	check(f.session.RequestPty("xterm-256color", 24, cols, ssh.TerminalModes{ssh.ECHO: 1}))
	f.Writer, err = f.session.StdinPipe()
	check(err)
	f.session.Stdout = w
	check(f.session.Shell())
	go func() {
		defer close(f.done)
		f.err = f.session.Wait()
		w.Close()
	}()
	stop := context.AfterFunc(ctx, f.Close)
	t.Cleanup(func() { stop(); f.Close() })
	return f
}

func (f *fixtureTerminal) Resize(cols, rows int) error {
	return f.session.WindowChange(rows, cols)
}
func (f *fixtureTerminal) Wait() error { <-f.done; return f.err }
func (f *fixtureTerminal) Close() {
	f.once.Do(func() { f.PipeReader.Close(); f.session.Close(); f.client.Close(); <-f.done })
}

func TestWindowsWorkerTerminal(t *testing.T) {
	if os.Getenv("SSHO_TEST_WINDOWS_CLIENT") == "" {
		t.Skip("set SSHO_TEST_WINDOWS_CLIENT")
	}
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSHO_TEST_GO_SHELL", "1")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := windowsTerminalSession(t, ctx, exec.Command(helper), func(term *fixtureTerminal, send func(string), wait terminalWait) {
		send("watch-size 143x31\r")
		wait("SIZE_READY")
		if err := term.Resize(143, 31); err != nil {
			t.Fatal(err)
		}
		wait("SIZE_MATCH")
		send("ping\r")
		wait("pong ")
		send("exit\r")
	})
	if err != nil {
		t.Fatalf("terminal: %v %s", err, out)
	}
}
