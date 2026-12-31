package pty

import (
	"os/exec"

	"github.com/jay-waves/sshore/internal/sys"
)

func startWorker(cmd *exec.Cmd) (func() error, error) {
	sys.DetachConsole(cmd)
	return cmd.Wait, cmd.Start()
}
