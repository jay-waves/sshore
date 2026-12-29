//go:build integration

package tests_test

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestNextIdle(t *testing.T) {
	exe := os.Getenv("SSHO_TEST_NEXT")
	if exe == "" {
		t.Skip("set SSHO_TEST_NEXT to ssho-next.exe")
	}
	t.Setenv("SSHO_TEST_WINDOWS_CLIENT", exe)
	helper, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	daemon := exec.CommandContext(ctx, exe, "daemon")
	daemon.Env = append(os.Environ(), "SHELL="+helper, "SSHO_TEST_GO_SHELL=1", "TMP="+t.TempDir())
	daemon.Stderr = os.Stderr
	out, err := daemon.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = daemon.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { daemon.Process.Kill(); daemon.Wait() }()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	_, path, ok := strings.Cut(line, " attach ")
	if !ok {
		t.Fatal(line)
	}
	client := exec.CommandContext(ctx, exe, "attach", strings.Trim(strings.TrimSpace(path), "\""))
	_, err = windowsTerminalSession(t, ctx, client, func(term *fixtureTerminal, send func(string), wait terminalWait) {
		wait("\x1b]0;" + helper + "\a")
		send("ping\r")
		wait("pong ")
		send("exit\r")
		wait("New shell")
		if err := term.Resize(100, 30); err != nil {
			t.Fatal(err)
		}
		wait("New shell")
		send("\r")
		wait("\x1b]0;" + helper + "\a")
		send("ping\r")
		wait("pong ")
		send("exit\r")
		wait("New shell")
		send("\x03")
	})
	if err != nil {
		t.Fatal(err)
	}
}
