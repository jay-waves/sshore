//go:build integration

package tests_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/pty"
	"golang.org/x/crypto/ssh"
)

const fixtureID pty.TaskID = 0x10000001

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
	manager pty.Manager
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
	f.Writer, err = f.manager.Start(fixtureID, pty.Launch{
		Worker: filepath.Join(filepath.Dir(os.Getenv("SSHO_TEST_WINDOWS_CLIENT")), "ssho-pty.exe"),
		KeyDir: keys, Home: os.Getenv("SSHO_HOME"), Directory: cmd.Dir,
		Environment: append(cmd.Environ(), "SHELL="+helper, "SSHO_TEST_FRONTEND="+string(args)),
		Cols:        cols, Rows: 24, Output: w, Stderr: os.Stderr,
	})
	check(err)
	go func() {
		defer close(f.done)
		code, err := f.manager.Wait(fixtureID)
		if err == nil && code != 0 {
			err = fmt.Errorf("frontend exited with %d", code)
		}
		f.err = err
		w.Close()
	}()
	stop := context.AfterFunc(ctx, f.Close)
	t.Cleanup(func() { stop(); f.Close() })
	return f
}

func (f *fixtureTerminal) Resize(size pty.Size) error {
	return f.manager.Resize(fixtureID, size.Cols, size.Rows)
}
func (f *fixtureTerminal) Wait() error { <-f.done; return f.err }
func (f *fixtureTerminal) Close() {
	f.once.Do(func() { f.PipeReader.Close(); f.manager.Close(fixtureID); <-f.done })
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
		if err := term.Resize(pty.Size{Cols: 143, Rows: 31}); err != nil {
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
