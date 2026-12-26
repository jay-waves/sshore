package terminal

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"
)

func TestConsoleChild(t *testing.T) {
	if os.Getenv("SSHO_TEST_CONSOLE_CHILD") != "1" {
		return
	}
	var line string
	if _, err := fmt.Scanln(&line); err != nil {
		os.Exit(2)
	}
	fmt.Println("received-" + line)
	os.Exit(17)
}

func startTestConsole(t *testing.T) *Terminal {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child, err := Start(Config{Program: exe, Args: []string{"-test.run=^TestConsoleChild$"}, Env: append(os.Environ(), "SSHO_TEST_CONSOLE_CHILD=1"), Size: Size{80, 24}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Close() })
	timer := time.AfterFunc(8*time.Second, func() { child.Close() })
	t.Cleanup(func() { timer.Stop() })
	return child
}

func TestConsoleKill(t *testing.T) {
	child := startTestConsole(t)
	if err := child.Signal("KILL"); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); !errors.Is(err, processExitError(137)) {
		t.Fatalf("exit %v", err)
	}
}

func TestConsole(t *testing.T) {
	child := startTestConsole(t)
	if err := child.Resize(Size{90, 30}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(child, "hello\r"); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(child)
	if err != nil || !bytes.Contains(data, []byte("received-hello")) {
		t.Fatalf("output %q, error %v", data, err)
	}
	if err := child.Wait(); !errors.Is(err, processExitError(17)) {
		t.Fatalf("exit %v", err)
	}
}
