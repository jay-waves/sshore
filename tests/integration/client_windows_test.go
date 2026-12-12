//go:build integration

package tests_test

import (
	"bufio"
	"context"
	json "encoding/json/v2"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/pty"
	"github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
	bolt "go.etcd.io/bbolt"
)

// The frontend runs inside the harness ConPTY's job. Start the real account
// daemon outside that job so its lifetime can span two frontend processes.
func windowsClient(t *testing.T) (context.Context, func(...string) *exec.Cmd) {
	t.Helper()
	return windowsClientWithDaemon(t, os.Getenv("SSHO_TEST_WINDOWS_CLIENT"))
}

func windowsClientWithDaemon(t *testing.T, daemonBinary string) (context.Context, func(...string) *exec.Cmd) {
	t.Helper()
	binary := os.Getenv("SSHO_TEST_WINDOWS_CLIENT")
	if binary == "" {
		t.Skip("set SSHO_TEST_WINDOWS_CLIENT to the built Windows executable on an isolated runner")
	}
	t.Setenv("SSHO_HOME", filepath.Join(t.TempDir(), "ssho"))
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", helper)
	t.Setenv("SSHO_TEST_GO_SHELL", "1")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	command := func(args ...string) *exec.Cmd { return exec.CommandContext(ctx, binary, args...) }
	daemonCtx, stopDaemon := context.WithTimeout(context.Background(), 75*time.Second)
	t.Cleanup(stopDaemon)
	daemon := exec.CommandContext(daemonCtx, daemonBinary, "daemon")
	stderr, err := daemon.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	ready := false
	t.Cleanup(func() {
		if ready {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			stop := exec.CommandContext(ctx, binary, "kill", "--all")
			stop.Stdin = strings.NewReader("kill\n")
			if out, err := stop.CombinedOutput(); err != nil {
				t.Errorf("stop fixture daemon: %v\n%s", err, out)
			}
		}
		_ = daemon.Process.Kill()
		_ = daemon.Wait()
	})
	reader := bufio.NewReader(stderr)
	line, err := reader.ReadString('\n')
	if err != nil || !strings.HasSuffix(strings.TrimSpace(line), " [INFO] Daemon running.") {
		t.Fatalf("fixture daemon did not start: %q (%v)", line, err)
	}
	ready = true
	go func() { _, _ = io.Copy(os.Stderr, reader) }()
	return ctx, command
}

func runWindowsTerminal(t *testing.T, ctx context.Context, cmd *exec.Cmd, run func(func(string), terminalWait)) (string, error) {
	t.Helper()
	cmd.Env = cmd.Environ()
	cmd.Args[0] = cmd.Path
	terminal, err := pty.Start(pty.Config{
		Cmd:  cmd,
		Size: pty.Size{Cols: 180, Rows: 24},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	stop := context.AfterFunc(ctx, func() { _ = terminal.Close() })
	defer stop()
	transcript := terminalDialogue(t, terminal, func(send func(string), wait terminalWait) {
		// ConPTY paints text with cursor movement and can omit the final newline.
		run(send, func(marker string, _ ...bool) string { return wait(marker, true) })
	})
	return transcript, terminal.Wait()
}

func windowsRun(t *testing.T, cmd *exec.Cmd) []byte {
	t.Helper()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", cmd.Args, err, out)
	}
	return out
}

func waitForSilentPeerExpiry(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(os.Getenv("SSHO_HOME"), "daemon", "daemon.json"))
	if err != nil {
		t.Fatal(err)
	}
	var daemon struct{ DataAddress, Token string }
	if err := json.Unmarshal(data, &daemon); err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp4", daemon.DataAddress, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	peer := map[string]any{"account_id": strings.Repeat("a", 32), "uid": 42, "kind": "mount", "protocol_version": ssh.ControlProtocolVersion}
	request, err := json.Marshal(map[string]any{
		"Token": daemon.Token, "ProtocolVersion": ssh.ControlProtocolVersion, "Kind": "lease", "Input": map[string]any{"peer": peer},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ssh.WriteControlFrame(conn, request, 4096); err != nil {
		t.Fatal(err)
	}
	if ack, err := ssh.ReadControlFrame(conn, 4096); err != nil || string(ack) != `""` {
		t.Fatalf("peer registration: %s (%v)", ack, err)
	}
	frame, err := ssh.ReadControlFrame(conn, 4096)
	if err != nil {
		t.Fatal(err)
	}
	var ready struct {
		Type      string `json:"type"`
		Heartbeat bool   `json:"heartbeat"`
	}
	if err := json.Unmarshal(frame, &ready); err != nil || ready.Type != "activity_ready" || !ready.Heartbeat {
		t.Fatalf("heartbeat negotiation: %s (%v)", frame, err)
	}
	if _, err := ssh.ReadControlFrame(conn, 4096); err != io.EOF {
		t.Fatalf("silent peer did not expire: %v", err)
	}
}

func TestWindowsConPTY(t *testing.T) {
	t.Run("local shell survives a heartbeat gap", func(t *testing.T) {
		fast := os.Getenv("SSHO_TEST_FAST_DAEMON")
		if fast == "" {
			t.Skip("run go run ./scripts test shell with the testclock daemon")
		}
		ctx, command := windowsClientWithDaemon(t, fast)
		dir := t.TempDir()
		out, err := runWindowsTerminal(t, ctx, command("sh"), func(send func(string), wait terminalWait) {
			wait("Connected ")
			send("remember " + dir + "\r")
			wait("WIN_READY=retained")
			// Wait for the same daemon to expire a silent peer. The local
			// frontend cannot have sent a regular 20s pulse in this interval.
			waitForSilentPeerExpiry(t)
			send("recall\r")
			wait("WIN_RESUMED=retained:" + dir)
			send("exit\r")
			wait("ssho>")
			send("exit\r")
		})
		if err != nil {
			t.Fatalf("resume: %v\n%s", err, out)
		}
	})

	t.Run("client exit follows retention policy", func(t *testing.T) {
		_, command := windowsClient(t)
		for _, scenario := range []struct {
			name string
			live bool
		}{{"client-exit", false}, {"client-live", true}} {
			args := []string{"shell", "--name", scenario.name}
			if scenario.live {
				args = append(args, "--live-on")
			}
			cmd := command(args...)
			cmd.Env = cmd.Environ()
			terminal, err := pty.Start(pty.Config{Cmd: cmd, Size: pty.Size{Cols: 100, Rows: 24}})
			if err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(terminal)
			var output strings.Builder
			for !strings.Contains(output.String(), "Connected :"+scenario.name) {
				b, err := reader.ReadByte()
				if err != nil {
					t.Fatalf("waiting for shell: %v", err)
				}
				output.WriteByte(b)
			}
			if err := terminal.Stop(); err != nil {
				t.Fatal(err)
			}
			_ = terminal.Close()
			deadline := time.Now().Add(10 * time.Second)
			for {
				list := string(windowsRun(t, command("pslist")))
				present := strings.Contains(list, "("+scenario.name+")")
				if present == scenario.live {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("shell retention after client exit: %s", list)
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
	})
	t.Run("colon opens the command console from an unnamed shell", func(t *testing.T) {
		ctx, command := windowsClient(t)
		out, err := runWindowsTerminal(t, ctx, command("shell"), func(send func(string), wait terminalWait) {
			wait("Connected ")
			send("\x02:")
			wait("ssho>")
			send("exit\r")
			wait("\x1b[?1049l")
			send("ping\r")
			wait("pong ")
			send("exit\r")
			wait("No shell attached.")
			wait("ssho>")
			send("exit\r")
		})
		if err != nil {
			t.Fatalf("command console: %v\n%s", err, out)
		}
	})
	t.Run("detach and reattach", func(t *testing.T) {
		ctx, command := windowsClient(t)
		testWindowsReattach(t, ctx, command)
	})
	t.Run("switch to a detached root and return to the parent", func(t *testing.T) {
		ctx, command := windowsClient(t)
		start := func(name string) *exec.Cmd {
			return command("shell", "--name", name, "--live-on")
		}
		if out, err := runWindowsTerminal(t, ctx, start("panel-target"), func(send func(string), wait terminalWait) {
			wait("Connected :panel-target", true)
			send("\x02d")
			wait("Detached from :panel-target")
			wait("ssho>", true)
			send("exit\r")
		}); err != nil {
			t.Fatalf("prepare detached root: %v\n%s", err, out)
		}
		taskID := func(name string) string {
			list := string(windowsRun(t, command("pslist")))
			for _, line := range strings.Split(list, "\n") {
				fields := strings.Fields(line)
				if len(fields) > 1 && strings.Contains(line, "("+name+")") && len(fields[0]) == 8 {
					return fields[0]
				}
			}
			t.Fatalf("shell %q missing:\n%s", name, list)
			return ""
		}
		id := taskID("panel-target")
		if out, err := runWindowsTerminal(t, ctx, start("panel-source"), func(send func(string), wait terminalWait) {
			wait("Connected :panel-source", true)
			parentID := taskID("panel-source")
			send("\x02a")
			wait("\x1b]0;ssho: :panel-target\a", true)
			send("\x02s")
			wait("ssho>", true)
			// Selecting the parent returns to its live shell. Selecting the detached
			// root by ID creates a new switch, which ends when that shell exits.
			send("attach " + parentID + "\r")
			wait("\x1b]0;ssho: :panel-source\a", true)
			send("\x02s")
			wait("ssho>", true)
			send(id + "\r")
			wait("unknown command")
			send("attach " + id + "\r")
			wait("\x1b]0;ssho: :panel-target\a", true)
			send("exit\r")
			wait("\x1b]0;ssho: :panel-source\a", true)
			send("exit\r")
			wait("ssho>", true)
			send("exit\r")
		}); err != nil {
			t.Fatalf("attach and command panels: %v\n%s", err, out)
		}
	})
	t.Run("confirmed shutdown", func(t *testing.T) {
		ctx, command := windowsClient(t)
		const endpoint = ":shutdown"
		out, err := runWindowsTerminal(t, ctx, command("shell", "--name", "shutdown"), func(_ func(string), wait terminalWait) {
			wait("Connected " + endpoint)
			stop := command("kill", "--all")
			stop.Stdin = strings.NewReader("y\n")
			windowsRun(t, stop)
			wait("Now in: calling terminal")
		})
		status, exited := errors.AsType[interface {
			error
			ExitCode() int
		}](err)
		if ctx.Err() != nil || err != nil && (!exited || status.ExitCode() != 1) {
			t.Fatalf("Windows terminal client: %v\n%s", err, out)
		}
		if out := string(windowsRun(t, command("kill", "--all"))); !strings.Contains(out, "No account daemon is running.") {
			t.Fatalf("shell client restarted the daemon:\n%s", out)
		}
	})
}

func testWindowsReattach(t *testing.T, ctx context.Context, command func(...string) *exec.Cmd) {
	t.Helper()
	run := func(cmd *exec.Cmd, steps func(func(string), terminalWait)) {
		t.Helper()
		if out, err := runWindowsTerminal(t, ctx, cmd, steps); err != nil {
			t.Fatalf("Windows terminal client: %v\n%s", err, out)
		}
	}
	directory := t.TempDir()
	const endpoint = ":conpty"
	run(command("shell", "--name", "conpty", "--live-on"), func(send func(string), wait terminalWait) {
		wait("Connected " + endpoint)
		send("remember " + directory + "\r")
		wait("WIN_READY=retained")
		send("\x02d")
		wait("Detached from " + endpoint)
		wait("No shell attached.")
		wait("ssho>", true)
		send("exit\r")
	})
	list := string(windowsRun(t, command("pslist")))
	var code string
	for _, line := range strings.Split(list, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 1 && strings.Contains(line, "(conpty)") && len(fields[0]) == 8 {
			code = fields[0]
			break
		}
	}
	if code == "" {
		t.Fatalf("detached shell is missing from the local list:\n%s", list)
	}
	run(command("a", code), func(send func(string), wait terminalWait) {
		wait("WIN_READY=retained")
		send("recall\r")
		wait("WIN_RESUMED=retained:" + directory)
		send("exit\r")
		wait("No shell attached.")
		wait("ssho>", true)
		send("exit\r")
	})
	if out := string(windowsRun(t, command("pslist"))); strings.Contains(out, "(conpty)") {
		t.Fatalf("exited shell still registered:\n%s", out)
	}
}

func TestWindowsInventoryReadPreservesDatabasePermissions(t *testing.T) {
	ctx, command := windowsClient(t)
	root := filepath.Join(os.Getenv("SSHO_HOME"), "state")
	connections := filepath.Join(root, "connections")
	if err := os.MkdirAll(connections, 0700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(connections, "participation.db")
	history, err := bolt.Open(db, 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := history.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{root, connections, db} {
		if err := sys.EnsurePrivateStatePath(name, name == root || name == connections); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := command("pslist").CombinedOutput(); err != nil {
		t.Fatalf("read private inventory: %v\n%s", err, out)
	}
	// An extra read ACE makes this database fail the current-user-only policy.
	acl := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "icacls.exe", append([]string{db}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("icacls: %v\n%s", err, out)
		}
		return string(out)
	}
	acl("/grant", "*S-1-1-0:R")
	defer acl("/remove:g", "*S-1-1-0")
	before := acl()
	if out, err := command("pslist").CombinedOutput(); err == nil || !strings.Contains(string(out), "private current-user ACL") {
		t.Fatalf("expected an inventory permission error, got %v\n%s", err, out)
	}
	if after := acl(); after != before {
		t.Fatalf("inventory read changed the ACL\nbefore: %s\nafter: %s", before, after)
	}
}
