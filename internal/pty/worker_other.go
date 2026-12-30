//go:build !linux

package pty

import (
	"os/exec"
	"runtime"

	"github.com/jay-waves/sshore/internal/sys"
)

func startWorker(cmd *exec.Cmd) (func() error, error) {
	if runtime.GOOS == "windows" {
		sys.DetachWorker(cmd)
	}
	return cmd.Wait, cmd.Start()
}
