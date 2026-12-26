//go:build integration

package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/windows"
)

func TestMain(m *testing.M) {
	if os.Getenv("SSHO_TEST_WORKER_CHILD") == "1" {
		time.Sleep(time.Minute)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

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
	t.Setenv("SSHO_TEST_WORKER_CHILD", "1")
	home := t.TempDir()
	launch := ptyLaunch{Worker: filepath.Join(filepath.Dir(client), "ssho-pty.exe"), Home: home, Directory: home, Output: io.Discard, Stderr: os.Stderr}
	var manager sessionManager
	start := func(id TaskID) *ptyBackend {
		t.Helper()
		if _, _, err := manager.startPTY(id, launch); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { manager.closePTY(id) })
		return manager.lookupPTY(id).ptyBackend
	}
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
			if err == nil && strings.EqualFold(name, launch.Worker) {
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
	old := start(first)
	if start(first+16) != old {
		t.Fatal("worker not shared")
	}
	if err := windows.TerminateProcess(worker(), 1); err != nil {
		t.Fatal(err)
	}
	for _, id := range []TaskID{first, first + 16} {
		select {
		case <-manager.lookupPTY(id).done:
		case <-time.After(5 * time.Second):
			t.Fatal("worker crash did not unblock session")
		}
		if _, err := manager.waitPTY(id); err == nil {
			t.Fatal("worker crash reported success")
		}
	}
	fresh := start(first + 32)
	if fresh == old || start(first+48) != fresh {
		t.Fatal("replacement not shared")
	}
	h := worker()
	manager.closePTY(first + 32)
	if manager.inspectPTY(first+48).PID <= 0 {
		t.Fatal("sibling lost")
	}
	manager.closePTY(first + 48)
	if result, err := windows.WaitForSingleObject(h, 5000); err != nil || result != windows.WAIT_OBJECT_0 {
		t.Fatalf("worker still running: %d %v", result, err)
	}
}
