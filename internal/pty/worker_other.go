//go:build !linux && !windows

package pty

import "os/exec"

func startWorker(cmd *exec.Cmd) (func() error, error) {
	return cmd.Wait, cmd.Start()
}
