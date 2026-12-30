//go:build integration && linux

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTerminalWorkerLifecycle(t *testing.T) {
	binary := os.Getenv("SSHO_TEST_CGROUP")
	if binary == "" {
		t.Skip("set SSHO_TEST_CGROUP")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WORKER", filepath.Join(filepath.Dir(binary), "ssho-pty"))
	t.Setenv("SHELL", "/bin/sh")
	w := &workspace{workerPath: filepath.Join(home, "launch")}
	if err := os.WriteFile(w.workerPath, []byte("#!/bin/sh\necho $$ > \"$HOME/pid\"\nexec \"$WORKER\" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if w.worker != nil {
			w.worker.Close()
		}
	}()
	a := startWorkerTest(t, w, 17)
	old := w.worker
	b := startWorkerTest(t, w, 33)
	if old != w.worker {
		t.Fatal("worker not shared")
	}
	data, err := os.ReadFile(filepath.Join(home, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		t.Fatal("invalid worker pid")
	}
	worker, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Release()
	// A detached job survives PTY hangup. The daemon must reap it
	// even when SIGKILL bypasses every Go defer in the worker.
	marker := filepath.Join(home, "orphan-group")
	if _, err = a.Write([]byte("setsid sh -c 'cat /proc/self/cgroup > \"" + marker + "\"; exec sleep 60' </dev/null >/dev/null 2>&1 &\n")); err != nil {
		t.Fatal(err)
	}
	var group string
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		data, _ := os.ReadFile(marker)
		if path, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "0::/"); ok && path != "" {
			group = filepath.Join("/sys/fs/cgroup", path)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("detached job did not start")
		}
	}
	workerGroup, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cgroup"))
	if err != nil {
		t.Fatal(err)
	}
	path, ok := strings.CutPrefix(strings.TrimSpace(string(workerGroup)), "0::/")
	if !ok || filepath.Join("/sys/fs/cgroup", path) != filepath.Dir(group) {
		t.Fatalf("shell %s is not a child of worker cgroup %q", group, workerGroup)
	}
	if err = worker.Kill(); err != nil {
		t.Fatal(err)
	}
	checkWorkerCrash(t, a, b)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Dir(group)); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker subtree survived SIGKILL: %s", group)
		}
	}
	c := startWorkerTest(t, w, 49)
	if old == w.worker {
		t.Fatal("worker not replaced")
	}
	checkSibling(t, c, startWorkerTest(t, w, 65))
}
