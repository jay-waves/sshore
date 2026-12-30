package pty

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"

	"github.com/jay-waves/sshore/internal/sys"
)

// The daemon stays outside the worker subtree and retains its kill handle.
// Start inside the group so even the first shell is covered after SIGKILL.
func startWorker(cmd *exec.Cmd) (func() error, error) {
	parent, err := sys.DelegatedCgroup()
	if err != nil {
		return nil, fmt.Errorf("PTY requires a delegated cgroup v2 subtree: %w", err)
	}
	group, dir, err := sys.NewTaskCgroup(parent)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(dir.Fd())}
	if err := cmd.Start(); err != nil {
		return nil, errors.Join(err, group.Remove())
	}
	return func() error {
		return errors.Join(cmd.Wait(), group.Kill(), group.Remove())
	}, nil
}
