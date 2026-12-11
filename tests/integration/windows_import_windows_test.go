//go:build integration

package tests_test

import (
	"context"
	"os/exec"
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
		wait("ssho>", true)
		send("exit\r")
	})
	if err != nil {
		t.Fatalf("check %s in managed shell: %v\n%s", key, err, out)
	}
}
