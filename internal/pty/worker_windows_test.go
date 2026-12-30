package pty

import (
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWorkerStartsWithoutConsoleWindow(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	wait, err := startWorker(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	if attr := cmd.SysProcAttr; attr == nil || attr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
		t.Fatal("PTY worker started without CREATE_NO_WINDOW")
	}
}
