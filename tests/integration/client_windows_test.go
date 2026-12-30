//go:build integration

package tests_test

import (
	"bufio"
	"context"
	"encoding/gob"
	json "encoding/json/v2"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jay-waves/sshore/internal/ssh"
	"github.com/jay-waves/sshore/internal/sys"
)

func windowsShellPrefix() string {
	if testingNext() {
		return "shell/"
	}
	return ":"
}

// A nested ConPTY can repaint the screen before the connection notice is
// visible. The OSC title identifies the active attachment across repaints.
func windowsShellID(t *testing.T, wait terminalWait) string {
	t.Helper()
	wait("\x1b]0;ssho: "+windowsShellPrefix(), true)
	id := strings.TrimSuffix(wait("\a", true), "\a")
	if _, err := strconv.ParseUint(id, 16, 32); err != nil || len(id) != 8 {
		t.Fatalf("invalid shell ID %q", id)
	}
	return id
}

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
	return windowsTerminalSession(t, ctx, cmd, func(_ *fixtureTerminal, send func(string), wait terminalWait) { run(send, wait) })
}

func windowsTerminalSession(t *testing.T, ctx context.Context, cmd *exec.Cmd, run func(*fixtureTerminal, func(string), terminalWait)) (string, error) {
	t.Helper()
	terminal := startFixtureTerminal(t, ctx, cmd, 180)
	defer terminal.Close()
	transcript := terminalDialogue(t, terminal, func(send func(string), wait terminalWait) {
		// ConPTY paints text with cursor movement and can omit the final newline.
		run(terminal, send, func(marker string, _ ...bool) string { return wait(marker, true) })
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
		Heartbeat bool
	}
	if err := json.Unmarshal(frame, &ready); err != nil || ready.Type != "activity_ready" || !ready.Heartbeat {
		t.Fatalf("heartbeat negotiation: %s (%v)", frame, err)
	}
	if _, err := ssh.ReadControlFrame(conn, 4096); err != io.EOF {
		t.Fatalf("silent peer did not expire: %v", err)
	}
}

func testingNext() bool {
	next := os.Getenv("SSHO_TEST_NEXT")
	return next != "" && next == os.Getenv("SSHO_TEST_WINDOWS_CLIENT")
}

func leaveIdle(send func(string), wait terminalWait) {
	if testingNext() {
		wait("New shell", true)
		send("\x03")
		return
	}
	wait("ssho>", true)
	send("exit\r")
}

func TestWindowsConPTY(t *testing.T) {
	t.Run("idle shell follows window changes without a keypress", func(t *testing.T) {
		ctx, command := windowsClient(t)
		out, err := windowsTerminalSession(t, ctx, command("sh"), func(terminal *fixtureTerminal, send func(string), wait terminalWait) {
			windowsShellID(t, wait)
			send("watch-size 143x31\r")
			wait("SIZE_READY")
			if err := terminal.Resize(143, 31); err != nil {
				t.Fatal(err)
			}
			wait("SIZE_MATCH")
			send("ping\r")
			wait("pong ")
			send("exit\r")
			leaveIdle(send, wait)
		})
		if err != nil {
			t.Fatalf("resize: %v\n%s", err, out)
		}
	})

	t.Run("local shell survives a heartbeat gap", func(t *testing.T) {
		fast := os.Getenv("SSHO_TEST_FAST_DAEMON")
		if fast == "" {
			t.Skip("build the integration target and run CTest integration-shell")
		}
		ctx, command := windowsClientWithDaemon(t, fast)
		dir := t.TempDir()
		out, err := runWindowsTerminal(t, ctx, command("sh"), func(send func(string), wait terminalWait) {
			windowsShellID(t, wait)
			send("remember " + dir + "\r")
			wait("WIN_READY=retained")
			// Wait for the same daemon to expire a silent peer. The local
			// frontend cannot have sent a regular 20s pulse in this interval.
			waitForSilentPeerExpiry(t)
			send("recall\r")
			wait("WIN_RESUMED=retained:" + dir)
			send("exit\r")
			leaveIdle(send, wait)
		})
		if err != nil {
			t.Fatalf("resume: %v\n%s", err, out)
		}
	})

	t.Run("client exit follows retention policy", func(t *testing.T) {
		ctx, command := windowsClient(t)
		for _, name := range []string{"shell", "screen"} {
			for _, resume := range []bool{false, true} {
				t.Logf("%s resume=%v", name, resume)
				persist := name == "screen"
				var id string
				connect := func(cmd *exec.Cmd, detach bool) {
					terminal := startFixtureTerminal(t, ctx, cmd, 180)
					defer terminal.Close()
					terminalDialogue(t, terminal, func(_ func(string), wait terminalWait) {
						current := windowsShellID(t, wait)
						if id != "" && id != current {
							t.Fatalf("attached %q, want %q", current, id)
						}
						id = current
						if detach {
							d := command("detach", "--ttl", "1h")
							d.Env = append(d.Environ(), "SSHO_ID="+id)
							windowsRun(t, d)
						}
						terminal.Close()
					})
				}
				connect(command(name), resume)
				if resume {
					connect(command("attach", id), false)
				}
				deadline := time.Now().Add(10 * time.Second)
				for {
					list := string(windowsRun(t, command("pslist")))
					present := strings.Contains(list, id)
					if present == persist {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("shell retention after client exit: %s", list)
					}
					time.Sleep(100 * time.Millisecond)
				}
			}
		}
	})
	t.Run("pslist samples the shell job without showing arguments", func(t *testing.T) {
		ctx, command := windowsClient(t)
		out, err := runWindowsTerminal(t, ctx, command("shell"), func(send func(string), wait terminalWait) {
			windowsShellID(t, wait)
			send("filter\r")
			wait("FILTER_READY")
			list := strings.ToLower(string(windowsRun(t, command("pslist"))))
			if !strings.Contains(list, "findstr.exe") || strings.Contains(list, "private-marker") {
				t.Fatalf("unexpected activity: %s", list)
			}
			send("done\r")
			wait("FILTER_DONE")
			if list := strings.ToLower(string(windowsRun(t, command("pslist")))); strings.Contains(list, "findstr.exe") {
				t.Fatalf("stale activity: %s", list)
			}
			send("exit\r")
			leaveIdle(send, wait)
		})
		if err != nil {
			t.Fatalf("foreground program: %v\n%s", err, out)
		}
	})
	if !testingNext() {
		t.Run("colon opens the command console from an unnamed shell", func(t *testing.T) {
			ctx, command := windowsClient(t)
			out, err := runWindowsTerminal(t, ctx, command("shell"), func(send func(string), wait terminalWait) {
				windowsShellID(t, wait)
				send("ping\r")
				wait("pong ")
				send("\x02:")
				wait("ssho>")
				// Wait for ConPTY to repaint the shell, not the inner VT mode command.
				send("exit\r")
				wait("pong ")
				send("ping\r")
				wait("pong ")
				send("exit\r")
				leaveIdle(send, wait)
			})
			if err != nil {
				t.Fatalf("command console: %v\n%s", err, out)
			}
		})
	}
	t.Run("detach and reattach", func(t *testing.T) {
		ctx, command := windowsClient(t)
		testWindowsReattach(t, ctx, command)
	})
	t.Run("switch to a detached root and return to the parent", func(t *testing.T) {
		ctx, command := windowsClient(t)
		var id string
		if out, err := runWindowsTerminal(t, ctx, command("shell"), func(send func(string), wait terminalWait) {
			id = windowsShellID(t, wait)
			send("\x02d")
			wait("Detached from " + windowsShellPrefix() + id)
			leaveIdle(send, wait)
		}); err != nil {
			t.Fatalf("prepare detached root: %v\n%s", err, out)
		}
		if out, err := runWindowsTerminal(t, ctx, command("shell"), func(send func(string), wait terminalWait) {
			parentID := windowsShellID(t, wait)
			send("\x02a")
			wait("\x1b]0;ssho: "+windowsShellPrefix()+id+"\a", true)
			if testingNext() {
				send("\x02p")
				wait("\x1b]0;ssho: "+windowsShellPrefix()+parentID+"\a", true)
				send("\x02a")
				wait("\x1b]0;ssho: "+windowsShellPrefix()+id+"\a", true)
			} else {
				send("\x02s")
				wait("ssho>", true)
				// Selecting the parent returns to its live shell. Selecting the detached
				// root by ID creates a new switch, which ends when that shell exits.
				send("attach " + parentID + "\r")
				wait("\x1b]0;ssho: "+windowsShellPrefix()+parentID+"\a", true)
				send("\x02s")
				wait("ssho>", true)
				send(id + "\r")
				wait("unknown command")
				send("attach " + id + "\r")
				wait("\x1b]0;ssho: "+windowsShellPrefix()+id+"\a", true)
			}
			send("exit\r")
			wait("\x1b]0;ssho: "+windowsShellPrefix()+parentID+"\a", true)
			send("exit\r")
			leaveIdle(send, wait)
		}); err != nil {
			t.Fatalf("attach and command panels: %v\n%s", err, out)
		}
	})
	t.Run("confirmed shutdown", func(t *testing.T) {
		ctx, command := windowsClient(t)
		out, err := runWindowsTerminal(t, ctx, command("shell"), func(_ func(string), wait terminalWait) {
			windowsShellID(t, wait)
			stop := command("kill", "--all")
			stop.Stdin = strings.NewReader("y\n")
			windowsRun(t, stop)
			wait("Now in: calling terminal")
		})
		status, exited := errors.AsType[interface {
			error
			ExitStatus() int
		}](err)
		if ctx.Err() != nil || err != nil && (!exited || status.ExitStatus() != 1) {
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
		out, err := runWindowsTerminal(t, ctx, cmd, steps)
		if err != nil {
			t.Fatalf("Windows terminal client: %v\n%s", err, out)
		}
		// ConPTY can paint the prompt and the notice in screen row order.
		if !testingNext() && !strings.Contains(out, "No shell attached.") {
			t.Fatalf("missing command console after shell: %q", out)
		}
	}
	directory := t.TempDir()
	var code string
	run(command("shell"), func(send func(string), wait terminalWait) {
		code = windowsShellID(t, wait)
		send("remember " + directory + "\r")
		wait("WIN_READY=retained")
		send("\x02d")
		wait("Detached from " + windowsShellPrefix() + code)
		leaveIdle(send, wait)
	})
	list := string(windowsRun(t, command("pslist")))
	if !strings.Contains(list, code) || !strings.Contains(list, "kept until next attach") {
		t.Fatalf("detached shell or retention missing from the local list:\n%s", list)
	}
	run(command("a", code), func(send func(string), wait terminalWait) {
		wait("WIN_READY=retained")
		send("recall\r")
		wait("WIN_RESUMED=retained:" + directory)
		send("exit\r")
		leaveIdle(send, wait)
	})
	if out := string(windowsRun(t, command("pslist"))); strings.Contains(out, code) {
		t.Fatalf("exited shell still registered:\n%s", out)
	}
}

func TestWindowsInventoryReadPreservesHistoryPermissions(t *testing.T) {
	binary := os.Getenv("SSHO_TEST_WINDOWS_CLIENT")
	if binary == "" {
		t.Skip("set SSHO_TEST_WINDOWS_CLIENT")
	}
	ctx := t.Context()
	t.Setenv("SSHO_HOME", filepath.Join(t.TempDir(), "ssho"))
	command := func(args ...string) *exec.Cmd { return exec.CommandContext(ctx, binary, args...) }
	root := filepath.Join(os.Getenv("SSHO_HOME"), "state")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(root, "history.gob")
	f, err := os.Create(db)
	if err != nil {
		t.Fatal(err)
	}
	if err = gob.NewEncoder(f).Encode(struct{ Recent []struct{ Host string } }{}); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{root, db} {
		if err := sys.EnsurePrivateStatePath(name, name == root); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := command("pslist").CombinedOutput(); err != nil {
		t.Fatalf("read private inventory: %v\n%s", err, out)
	}
	// An extra read ACE makes this history file fail the current-user-only policy.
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
