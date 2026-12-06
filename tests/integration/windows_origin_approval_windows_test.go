//go:build integration

package tests_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testWindowsOriginApproval(t *testing.T, host string, command func(...string) *exec.Cmd, run func(*testing.T, string, func(func(string), terminalWait))) {
	t.Helper()
	endpoint := host + ":ci-origin"
	point := t.TempDir()
	var mountName string
	t.Cleanup(func() {
		if mountName != "" {
			windowsRun(t, command("kill", mountName))
		}
	})
	run(t, endpoint, func(send func(string), wait terminalWait) {
		wait("Connected " + endpoint)
		send("set RESULT=ORIGIN\r")
		send("mkdir ci-origin-first\r")
		send("cd ci-origin-first\r")
		send("echo imported-directory>marker.txt\r")
		send("ssho import ::\r")
		wait("Mountpoint (Enter to approve", true)
		send("\x03")
		wait("approval cancelled")
		wait("C:\\Users\\sshore-fixture\\ci-origin-first>", true)
		send("ssho import ::\r")
		wait("Mountpoint (Enter to approve", true)
		send(point + "\r")
		line := wait("Started mount/")
		_, task, _ := strings.Cut(line, "Started mount/")
		mountName, _, _ = strings.Cut(strings.TrimSpace(task), ":")
		if mountName == "" {
			t.Fatalf("missing imported resource identity: %s", line)
		}
		wait("C:\\Users\\sshore-fixture\\ci-origin-first>", true)
		send("exit\r")
	})
	if got, err := os.ReadFile(filepath.Join(point, "marker.txt")); err != nil || strings.TrimSpace(string(got)) != "imported-directory" {
		t.Fatalf("read imported remote directory %q: %v", got, err)
	}
}
