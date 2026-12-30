package pty

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

func startWorker(cmd *exec.Cmd) (func() error, error) {
	// Only the shell needs a pseudoconsole. CREATE_NO_WINDOW also starts a hidden conhost.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
	return cmd.Wait, cmd.Start()
}
