package terminal

import (
	"errors"
	"os"
	"sync"

	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/sys/unix"
)

type platformTerminal struct {
	childMu    sync.Mutex
	signalSafe bool
	stop       func() error
}

func (t *Terminal) startChild(_ string) error {
	t.stop = sync.OnceValue(func() error { return stopTerminal(t.exited, t.closeMaster, t.forceChild) })
	return t.cmd.Start()
}

func (t *Terminal) Close() error { return t.stop() }

func (t *Terminal) waitChild() error {
	fd, err := unix.Kqueue()
	if err == nil {
		unix.CloseOnExec(fd)
		defer unix.Close(fd)
		event := unix.Kevent_t{Ident: uint64(t.cmd.Process.Pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}
		if _, err = unix.Kevent(fd, []unix.Kevent_t{event}, nil, nil); err == nil {
			// The PID stays reserved until Wait reaps the child. Disable
			// signaling under the same lock before entering Wait.
			t.childMu.Lock()
			t.signalSafe = true
			t.childMu.Unlock()
			var events [1]unix.Kevent_t
			for {
				if _, err = unix.Kevent(fd, nil, events[:], nil); err != unix.EINTR {
					break
				}
			}
			t.childMu.Lock()
			t.signalSafe = false
			t.childMu.Unlock()
		}
	}
	return t.cmd.Wait()
}

func (t *Terminal) forceChild() error {
	t.childMu.Lock()
	defer t.childMu.Unlock()
	if !t.signalSafe {
		return errors.New("cannot safely signal the shell")
	}
	if err := t.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

const (
	getAttr  = unix.TIOCGETA
	setAttr  = unix.TIOCSETA
	disabled = 255
)

func platformMode(t *unix.Termios, op byte, v uint32) {
	speed, ok := baud[v]
	if !ok {
		return
	}
	if op == 128 {
		t.Ispeed = uint64(speed)
	} else if op == 129 {
		t.Ospeed = uint64(speed)
	}
}

func (t *Terminal) Inspect() (string, string) {
	shell := process.Process{Pid: int32(t.PID())}
	dir, _ := shell.Cwd()
	group, err := t.ForegroundGroup()
	if err != nil || group <= 1 || group == t.PID() {
		return dir, ""
	}
	foreground := process.Process{Pid: int32(group)}
	name, _ := foreground.Name()
	return dir, name
}
