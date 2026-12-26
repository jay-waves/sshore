package terminal

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

type platformTerminal struct {
	cgroup *TaskCgroup
}

func (t *Terminal) startChild(parent string) error {
	group, dir, err := NewTaskCgroup(parent)
	if err != nil {
		return fmt.Errorf("create terminal cgroup: %w", err)
	}
	defer dir.Close()
	t.cmd.SysProcAttr.UseCgroupFD = true
	t.cmd.SysProcAttr.CgroupFD = int(dir.Fd())
	if err := t.cmd.Start(); err != nil {
		return errors.Join(fmt.Errorf("start shell in task cgroup: %w", err), group.Remove())
	}
	t.cgroup = group
	return nil
}

// waitTerminalChild parks in Go's I/O poller until a started child exits, then reaps it.
// The caller must own the command's single Wait call.
func (t *Terminal) waitChild() error {
	awaitExit(t.cmd.Process.Pid)
	return errors.Join(t.cmd.Wait(), t.cgroup.Kill(), t.cgroup.Remove())
}

func (t *Terminal) Close() error {
	err := errors.Join(t.cgroup.Kill(), t.closeMaster())
	if err == nil {
		<-t.exited
	}
	return err
}

// The child is still unreaped, so its PID remains reserved while opening the
// pidfd. Park in Go's I/O poller before reaping to avoid a blocked OS thread
// per live terminal. When pidfds or polling are unavailable, cmd.Wait reaps
// the child directly.
func awaitExit(pid int) {
	fd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if err != nil {
		return
	}
	file := os.NewFile(uintptr(fd), "terminal-pidfd")
	defer file.Close()
	raw, err := file.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Read(func(fd uintptr) bool {
		// Check readiness even on the first call, since the child may
		// already have exited before the runtime arms this read.
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		for {
			n, err := unix.Poll(poll, 0)
			if err != unix.EINTR {
				return n != 0 || err != nil
			}
		}
	})
}

const (
	getAttr  = unix.TCGETS
	setAttr  = unix.TCSETS
	disabled = 0
)

func platformMode(t *unix.Termios, op byte, v uint32) {
	switch op {
	case 37:
		setFlag(&t.Iflag, unix.IUCLC, v)
	case 52:
		setFlag(&t.Lflag, unix.XCASE, v)
	case 71:
		setFlag(&t.Oflag, unix.OLCUC, v)
	case 128, 129:
		if speed, ok := baud[v]; ok {
			if op == 129 {
				t.Cflag = t.Cflag&^unix.CBAUD | speed
			} else {
				t.Cflag = t.Cflag&^unix.CIBAUD | speed<<16
			}
		}
	}
}

func (t *Terminal) Inspect() (string, string) {
	dir, _ := os.Readlink("/proc/" + strconv.Itoa(t.PID()) + "/cwd")
	group, err := t.ForegroundGroup()
	if err != nil || group <= 1 || group == t.PID() {
		return dir, ""
	}
	data, _ := os.ReadFile("/proc/" + strconv.Itoa(group) + "/comm")
	return dir, strings.TrimSuffix(string(data), "\n")
}
