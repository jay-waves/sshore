//go:build integration

package tests_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	clientHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		t.Fatalf("client hostname: %q, %v", hostname, err)
	}
	marker, err := os.CreateTemp(clientHome, "ssho-origin-export-*.txt")
	if err != nil {
		t.Fatal(err)
	}
	markerName := filepath.Base(marker.Name())
	const markerText = "exported-client-home"
	if _, err := marker.WriteString(markerText); err != nil {
		t.Fatal(err)
	}
	if err := marker.Close(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(marker.Name()) })
	run(t, endpoint, func(send func(string), wait terminalWait) {
		wait("Connected " + endpoint)
		send("set RESULT=ORIGIN\r")
		send("ssho mount ::\r")
		wait("Export this client's home directory")
		wait("Export this client's home directory? [y/N]:", true)
		send("n\r")
		wait("approval declined")
		wait("C:\\Users\\sshore-fixture>", true)
		send("echo RESULT=%RESULT%\r")
		wait("RESULT=ORIGIN")
		send("ssho mount ::\r")
		wait("Export this client's home directory? [y/N]:", true)
		send("y\r")
		wait("C:\\Users\\sshore-fixture>", true)
		send("echo MOUNT_STATUS=%ERRORLEVEL%\r")
		wait("MOUNT_STATUS=0")
		send("type \"%USERPROFILE%\\mnt\\" + hostname + "\\" + markerName + "\"\r")
		wait(markerText)
		wait("C:\\Users\\sshore-fixture>", true)
		send("exit 0\r")
	})
	// This client owns a disposable daemon. Its one mount survives the shell.
	listing := string(windowsRun(t, command("pslist")))
	var mounts []string
	for _, line := range strings.Split(listing, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[2] == "mount" {
			mounts = append(mounts, fields[0])
		}
	}
	if len(mounts) != 1 {
		t.Fatalf("expected one exported mount after the shell exited:\n%s", listing)
	}
	windowsRun(t, command("kill", mounts[0]))
}
