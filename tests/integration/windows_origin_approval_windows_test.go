//go:build integration

package tests_test

import (
	"os/exec"
	"testing"
)

func testWindowsOriginApproval(t *testing.T, host string, command func(...string) *exec.Cmd, run func(*testing.T, string, func(func(string), terminalWait))) {
	t.Helper()
	endpoint := host + ":ci-origin"
	run(t, endpoint, func(send func(string), wait terminalWait) {
		wait("Connected " + endpoint)
		send("set RESULT=ORIGIN\r")
		send("mkdir ci-origin-first\r")
		send("cd ci-origin-first\r")
		send("ssho import ::\r")
		wait("Mountpoint (Enter to approve", true)
		send("\x03")
		wait("approval cancelled")
		wait("C:\\Users\\sshore-fixture>", true)
		send("exit\r")
	})
}
