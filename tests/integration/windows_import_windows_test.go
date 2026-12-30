//go:build integration

package tests_test

import (
	"context"
	"os/exec"
	"testing"
)

func checkWindowsImportEnv(t *testing.T, ctx context.Context, command func(...string) *exec.Cmd, key, value string) {
	t.Helper()
	out, err := runWindowsTerminal(t, ctx, command("sh", ":"), func(send func(string), wait terminalWait) {
		connectedID(t, wait)
		send("check-env " + key + "=" + value + "\r")
		wait("ENV_OK")
		send("exit\r")
		leaveIdle(send, wait)
	})
	if err != nil {
		t.Fatalf("check %s in managed shell: %v\n%s", key, err, out)
	}
}
