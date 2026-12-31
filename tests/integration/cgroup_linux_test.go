//go:build integration && linux

package tests_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

// Both the session leader and its child must remain under task control
// even after setsid, stdio redirection and frontend detachment.
func TestShellCgroup(t *testing.T) {
	binary := os.Getenv("SSHO_TEST_CGROUP")
	if binary == "" {
		t.Skip("run the Linux integration target")
	}
	t.Setenv("SSHO_HOME", filepath.Join(t.TempDir(), ".ssho"))
	t.Setenv("SSHO_ID", "")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	start := func() (string, string) {
		t.Helper()
		marker := filepath.Join(t.TempDir(), "group")
		var id string
		cmd := exec.CommandContext(ctx, binary, "sh", "--no-profile", "--no-login")
		terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 120})
		if err != nil {
			t.Fatal(err)
		}
		defer terminal.Close()
		defer context.AfterFunc(ctx, func() { terminal.Close() })()
		defer func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		}()
		transcript := terminalDialogue(t, terminal, func(send func(string), wait terminalWait) {
			id = connectedID(t, wait)
			send(fmt.Sprintf("%q sh --breakaway -- cat /proc/self/cgroup > %q\n", binary, marker+".outside"))
			send(fmt.Sprintf("setsid sh -c 'sleep 60 & cat /proc/$!/cgroup > %q; wait' </dev/null >/dev/null 2>&1 &\n", marker))
			send(fmt.Sprintf("while [ ! -s %q ]; do sleep 0.05; done; printf 'group_%%s\\n' ready\n", marker))
			wait("group_ready")
			send("\x02d")
			wait("Detached from ", true)
			wait("New shell", true)
			send("\x03")
		})
		if err := cmd.Wait(); err != nil {
			t.Fatalf("terminal client: %v\n%s", err, transcript)
		}
		t.Cleanup(func() { _ = exec.Command(binary, "kill", id).Run() })
		data, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		path, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "0::/")
		if !ok || path == "" {
			t.Fatalf("no task cgroup in %q", data)
		}
		outside, err := os.ReadFile(marker + ".outside")
		if err != nil {
			t.Fatal(err)
		}
		parent, ok := strings.CutPrefix(strings.TrimSpace(string(outside)), "0::/")
		if !ok || filepath.Dir(filepath.Dir(path)) != parent {
			t.Fatalf("expected daemon/worker/shell hierarchy, daemon %q, descendant %q", outside, data)
		}
		return id, filepath.Join("/sys/fs/cgroup", path)
	}
	target, first := start()
	_, second := start()
	if first == second {
		t.Fatal("different tasks share a cgroup")
	}
	if out, err := exec.CommandContext(ctx, binary, "kill", target).CombinedOutput(); err != nil {
		t.Fatalf("kill: %s (%v)", out, err)
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Fatalf("stopped task cgroup still exists: %s (%v)", first, err)
	}
	if data, err := os.ReadFile(filepath.Join(second, "cgroup.events")); err != nil || !strings.Contains(string(data), "populated 1") {
		t.Fatalf("sibling cgroup: %s (%v)", data, err)
	}
}
