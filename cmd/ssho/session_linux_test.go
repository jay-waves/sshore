//go:build integration && linux

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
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
	if err = worker.Kill(); err != nil {
		t.Fatal(err)
	}
	checkWorkerCrash(t, a, b)
	c := startWorkerTest(t, w, 49)
	if old == w.worker {
		t.Fatal("worker not replaced")
	}
	checkSibling(t, c, startWorkerTest(t, w, 65))
}
