package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestConsoleChild(t *testing.T) {
	if os.Getenv("SSHO_TEST_CONSOLE_CHILD") != "1" {
		return
	}
	for {
		var line string
		if _, err := fmt.Scanln(&line); err != nil {
			os.Exit(2)
		}
		if line == "quit" {
			os.Exit(17)
		}
		var info windows.ConsoleScreenBufferInfo
		if err := windows.GetConsoleScreenBufferInfo(windows.Stdout, &info); err != nil {
			os.Exit(3)
		}
		fmt.Printf("reply-%s-%dx%d!\n", line, info.Size.X, info.Size.Y)
	}
}

func startTestConsole(t *testing.T, size Size) *Terminal {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child, err := Start(Config{Program: exe, Args: []string{"-test.run=^TestConsoleChild$"}, Env: append(os.Environ(), "SSHO_TEST_CONSOLE_CHILD=1"), Size: size})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Close() })
	timer := time.AfterFunc(8*time.Second, func() { child.Close() })
	t.Cleanup(func() { timer.Stop() })
	return child
}

func TestConsoleSignals(t *testing.T) {
	for name, code := range map[string]processExitError{"TERM": 143, "KILL": 137} {
		t.Run(name, func(t *testing.T) {
			child := startTestConsole(t, Size{80, 24})
			if err := child.Signal(name); err != nil {
				t.Fatal(err)
			}
			if err := child.Wait(); !errors.Is(err, code) {
				t.Fatalf("exit %v, want %d", err, code)
			}
		})
	}
}

func TestConsole(t *testing.T) {
	a := startTestConsole(t, Size{80, 24})
	b := startTestConsole(t, Size{100, 30})
	outA, outB := bufio.NewReader(a), bufio.NewReader(b)
	reply := func(child *Terminal, out *bufio.Reader, key, size string) {
		t.Helper()
		if _, err := io.WriteString(child, key+"\r"); err != nil {
			t.Fatal(err)
		}
		want := []byte("reply-" + key + "-" + size + "!")
		for {
			data, err := out.ReadBytes('!')
			if err != nil {
				t.Fatalf("waiting for %q: %q, %v", want, data, err)
			}
			if bytes.HasSuffix(data, want) {
				return
			}
			// Resizing A can repaint its previous screen before the new reply.
			if key != "c" || !bytes.HasSuffix(data, []byte("reply-a-80x24!")) {
				t.Fatalf("expected %q, got %q", want, data)
			}
		}
	}
	finish := func(child *Terminal, out *bufio.Reader) {
		t.Helper()
		if _, err := io.WriteString(child, "quit\r"); err != nil {
			t.Fatal(err)
		}
		// The output must reach EOF before the host closes either pipe.
		data, err := io.ReadAll(out)
		if err != nil || bytes.Contains(data, []byte("reply-")) {
			t.Fatalf("unexpected trailing output %q, error %v", data, err)
		}
		if err := child.Wait(); !errors.Is(err, processExitError(17)) {
			t.Fatalf("exit %v", err)
		}
	}
	reply(a, outA, "a", "80x24")
	reply(b, outB, "b", "100x30")
	if err := a.Resize(Size{90, 28}); err != nil {
		t.Fatal(err)
	}
	reply(a, outA, "c", "90x28")
	finish(a, outA)
	reply(b, outB, "d", "100x30")
	finish(b, outB)
}
