//go:build integration

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jay-waves/sshore/internal/pty"

	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/windows"
)

func TestTerminalWorkerLifecycle(t *testing.T) {
	client := os.Getenv("SSHO_TEST_WINDOWS_CLIENT")
	if client == "" {
		t.Skip("set SSHO_TEST_WINDOWS_CLIENT")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", exe)
	t.Setenv("SSHO_WORKSPACE_FIXTURE", "1")
	path := filepath.Join(filepath.Dir(client), "ssho-pty.exe")
	w := &workspace{workerPath: path}
	defer func() {
		if w.worker != nil {
			w.worker.Close()
		}
	}()
	start := func(id TaskID) *pty.Session { return startWorkerTest(t, w, id) }
	worker := func() windows.Handle {
		t.Helper()
		self, err := process.NewProcess(int32(os.Getpid()))
		if err != nil {
			t.Fatal(err)
		}
		children, err := self.Children()
		if err != nil {
			t.Fatal(err)
		}
		for _, child := range children {
			name, err := child.Exe()
			if err == nil && strings.EqualFold(name, path) {
				h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(child.Pid))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { windows.CloseHandle(h) })
				return h
			}
		}
		t.Fatal("worker missing")
		return 0
	}
	const first = TaskID(TaskShell) | 0x10
	a := start(first)
	old := w.worker
	b := start(first + 16)
	if old != w.worker {
		t.Fatal("worker not shared")
	}
	if err := windows.TerminateProcess(worker(), 1); err != nil {
		t.Fatal(err)
	}
	checkWorkerCrash(t, a, b)
	c := start(first + 32)
	if old == w.worker {
		t.Fatal("worker not replaced")
	}
	d := start(first + 48)
	h := worker()
	checkSibling(t, c, d)
	w.worker.Close()
	if result, err := windows.WaitForSingleObject(h, 5000); err != nil || result != windows.WAIT_OBJECT_0 {
		t.Fatalf("worker still running: %d %v", result, err)
	}
}
