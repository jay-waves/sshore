package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestConsoleChild(t *testing.T) {
	if os.Getenv("SSHO_TEST_DESCENDANT") == "1" {
		time.Sleep(time.Minute)
		os.Exit(1)
	}
	if os.Getenv("SSHO_TEST_CONSOLE_CHILD") != "1" {
		return
	}
	for {
		var line string
		if _, err := fmt.Scanln(&line); err != nil {
			os.Exit(2)
		}
		if line == "tree" {
			cmd := exec.Command(os.Args[0], "-test.run=^TestConsoleChild$")
			cmd.Env = append(os.Environ(), "SSHO_TEST_DESCENDANT=1")
			if cmd.Start() != nil {
				os.Exit(4)
			}
			if os.WriteFile(os.Getenv("SSHO_TEST_PID_FILE"), []byte(strconv.Itoa(cmd.Process.Pid)), 0600) != nil {
				os.Exit(5)
			}
			for {
				fmt.Print("blocked output\r\n")
			}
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

func TestConsoleCloseTree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pid")
	t.Setenv("SSHO_TEST_PID_FILE", path)
	child := startTestConsole(t, Size{80, 24})
	if _, err := io.WriteString(child, "tree\r"); err != nil {
		t.Fatal(err)
	}
	var pid int
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		data, _ := os.ReadFile(path)
		if pid, _ = strconv.Atoi(string(data)); pid > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pid <= 0 {
		t.Fatal("no descendant")
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	if result, err := windows.WaitForSingleObject(h, 3000); err != nil || result != windows.WAIT_OBJECT_0 {
		t.Fatalf("descendant still running: %d %v", result, err)
	}
}
