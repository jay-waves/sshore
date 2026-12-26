//go:build !windows

package sys

import (
	"errors"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// ExitSignal returns the SSH signal name and native signal number.
func ExitSignal(err error) (string, int) {
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			sig := status.Signal()
			return strings.TrimPrefix(unix.SignalName(sig), "SIG"), int(sig)
		}
	}
	return "", 0
}

// SignalGroup sends an SSH signal to a foreground process group.
func SignalGroup(group int, name string) error {
	if group <= 1 {
		return unix.ESRCH
	}
	switch name {
	case "ABRT", "ALRM", "FPE", "HUP", "ILL", "INT", "KILL", "PIPE", "QUIT", "SEGV", "TERM", "USR1", "USR2", "TSTP", "CONT", "WINCH":
	default:
		return unix.EINVAL
	}
	return unix.Kill(-group, unix.SignalNum("SIG"+name))
}
