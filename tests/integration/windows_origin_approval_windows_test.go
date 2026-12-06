//go:build integration

package tests_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func checkWindowsImportEnv(t *testing.T, ctx context.Context, command func(...string) *exec.Cmd, key, value string) {
	t.Helper()
	out, err := runWindowsTerminal(t, ctx, command("sh", ":", "--no-profile"), func(send func(string), wait terminalWait) {
		wait("Connected :")
		send(`if /i "%` + key + `%"=="` + value + `" (set IMPORT_CHECK=OK) else (set IMPORT_CHECK=WRONG)` + "\r")
		send("echo import-check=%IMPORT_CHECK%\r")
		wait("import-check=OK")
		send("exit\r")
		wait("ssho on local>", true)
		send("exit\r")
	})
	if err != nil {
		t.Fatalf("check %s in managed shell: %v\n%s", key, err, out)
	}
}

func testWindowsOriginApproval(t *testing.T, host string, command func(...string) *exec.Cmd, run func(*testing.T, string, func(func(string), terminalWait))) {
	t.Helper()
	endpoint := host + ":ci-origin"
	point := filepath.Join(t.TempDir(), "import")
	var mountName string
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
		wait("Started mount/")
		line := ansi.Strip(wait(":"))
		task, _, _ := strings.Cut(line, ":")
		mountName = strings.TrimSpace(task)
		if mountName == "" {
			t.Fatalf("missing imported resource identity: %s", line)
		}
		wait("C:\\Users\\sshore-fixture\\ci-origin-first>", true)
		send("exit\r")
	})
	if got, err := os.ReadFile(filepath.Join(point, "marker.txt")); err != nil || strings.TrimSpace(string(got)) != "imported-directory" {
		t.Fatalf("read imported remote directory %q: %v", got, err)
	}
	windowsRun(t, command("kill", mountName))
}
