//go:build integration

package tests_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/ptyipc"
)

// Run the frontend under ConPTY without treating the harness as a parent shell.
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

type fixtureExit int

func (e fixtureExit) Error() string   { return fmt.Sprintf("terminal exited with code %d", e) }
func (e fixtureExit) ExitStatus() int { return int(e) }

type fixtureTerminal struct {
	*io.PipeReader
	io.Writer
	session *ptyipc.Session
	client  *ptyipc.Client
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
	helper, err := os.Executable()
	check(err)
	args, err := json.Marshal(append([]string{cmd.Path}, cmd.Args[1:]...))
	check(err)
	r, w := io.Pipe()
	f := &fixtureTerminal{PipeReader: r, done: make(chan struct{})}
	worker := filepath.Join(filepath.Dir(os.Getenv("SSHO_TEST_WINDOWS_CLIENT")), "ssho-pty.exe")
	env := append(cmd.Environ(), "SHELL="+helper, "SSHO_TEST_FRONTEND="+string(args))
	f.client, err = ptyipc.Dial(worker, env, os.Stderr)
	check(err)
	t.Cleanup(func() { f.client.Close() })
	f.session, err = f.client.NewSession()
	check(err)
	_, err = f.session.Start(ptyipc.Start{ID: "10000001", Home: os.Getenv("SSHO_HOME"), Directory: cmd.Dir, Term: "xterm-256color", Rows: 24, Cols: cols})
	check(err)
	f.Writer = f.session.Data
	go func() {
		defer close(f.done)
		code, err := f.session.Wait(w, nil)
		f.err = err
		if err == nil && code != 0 {
			f.err = fixtureExit(code)
		}
		w.Close()
	}()
	stop := context.AfterFunc(ctx, f.Close)
	t.Cleanup(func() { stop(); f.Close() })
	return f
}

func (f *fixtureTerminal) Resize(cols, rows int) error {
	return f.session.Send(ptyipc.Request{Rows: rows, Cols: cols})
}
func (f *fixtureTerminal) Wait() error { <-f.done; return f.err }
func (f *fixtureTerminal) Close() {
	f.once.Do(func() { f.PipeReader.Close(); f.session.Close(); f.client.Close(); <-f.done })
}

func TestWindowsWorkerTerminal(t *testing.T) {
	if os.Getenv("SSHO_TEST_WINDOWS_CLIENT") == "" {
		t.Skip("set SSHO_TEST_WINDOWS_CLIENT")
	}
	t.Run("SSH", testWorkerSSH)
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
		// Cancel another terminal on the same worker, then reuse the first.
		sibling, err := term.client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer sibling.Close()
		info, err := sibling.Start(ptyipc.Start{ID: "10000002", Term: "xterm", Cols: 80, Rows: 24})
		if err != nil || info.PID <= 0 {
			t.Fatalf("second session: %v %v", info, err)
		}
		if err := sibling.Cancel(); err != nil {
			t.Fatal(err)
		}
		if code, err := sibling.Wait(io.Discard, nil); code != 1 || err != nil {
			t.Fatalf("cancelled sibling: %d %v", code, err)
		}
		send("ping\r")
		wait("pong ")
		send("exit\r")
	})
	if err != nil {
		t.Fatalf("terminal: %v %s", err, out)
	}
}
