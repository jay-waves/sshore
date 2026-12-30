//go:build linux || (darwin && arm64)

package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	nativepty "github.com/creack/pty"
	"github.com/jay-waves/sshore/internal/sys"
	"golang.org/x/sys/unix"
)

type Terminal struct {
	master      *os.File
	cmd         *exec.Cmd
	closeMaster func() error
	wait        func() error
	exited      chan struct{}
	platformTerminal
}

func openTerminalPair() (*os.File, *os.File, error) {
	original, slave, err := nativepty.Open()
	if err != nil {
		return nil, nil, err
	}
	defer original.Close()

	// The dependency opens a blocking master. Register the nonblocking
	// duplicate with Go's I/O poller at construction to enable deadlines.
	fd, err := unix.FcntlInt(original.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		_ = slave.Close()
		return nil, nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		_ = slave.Close()
		return nil, nil, err
	}
	master := os.NewFile(uintptr(fd), original.Name())
	if err := master.SetWriteDeadline(time.Time{}); err != nil {
		_ = master.Close()
		_ = slave.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

func (c Config) findExecutable(path string) (string, error) {
	if !filepath.IsAbs(path) {
		var err error
		path, err = filepath.Abs(filepath.Join(c.Dir, path))
		if err != nil {
			return "", err
		}
	}
	return exec.LookPath(path)
}

// Start owns the command and its controlling terminal from creation to Wait.
func Start(c Config) (result *Terminal, _ error) {
	if err := c.Size.validate(); err != nil {
		return nil, err
	}
	path, err := c.executablePath()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(path, c.Args...)
	cmd.Args[0] = c.Program
	cmd.Env, cmd.Dir = c.Env, c.Dir
	master, slave, err := openTerminalPair()
	if err != nil {
		return nil, err
	}
	defer func() {
		if result == nil {
			_ = master.Close()
		}
	}()
	terminal := &Terminal{master: master, cmd: cmd, closeMaster: sync.OnceValue(master.Close), exited: make(chan struct{})}
	defer slave.Close()
	fd := int(slave.Fd())
	attrs, err := unix.IoctlGetTermios(fd, getAttr)
	if err != nil {
		return nil, err
	}
	attrs.Iflag |= unix.ICRNL | unix.IXON
	attrs.Oflag |= unix.OPOST | unix.ONLCR
	attrs.Lflag |= unix.ECHO
	if err := unix.IoctlSetTermios(fd, setAttr, attrs); err != nil {
		return nil, err
	}
	if err := terminal.setWinsize(&unix.Winsize{Col: c.Size.Cols, Row: c.Size.Rows}); err != nil {
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := terminal.startChild(); err != nil {
		return nil, err
	}
	// A descendant may retain the slave after the shell exits. Reap the shell
	// independently, then bound output draining so it cannot keep the session alive.
	terminal.wait = sync.OnceValue(func() error {
		err := terminal.waitChild()
		close(terminal.exited)
		_ = master.SetReadDeadline(time.Now().Add(time.Second))
		return err
	})
	go terminal.Wait()
	return terminal, nil
}

func (t *Terminal) Read(p []byte) (int, error) {
	n, err := t.master.Read(p)
	// EIO marks the last slave closing; the read deadline ends post-exit draining.
	if errors.Is(err, syscall.EIO) || errors.Is(err, os.ErrDeadlineExceeded) {
		err = io.EOF
	}
	return n, err
}
func (t *Terminal) Write(p []byte) (int, error) { return t.master.Write(p) }
func (t *Terminal) Resize(s Size) error {
	if err := s.validate(); err != nil {
		return err
	}
	return t.setWinsize(&unix.Winsize{Col: s.Cols, Row: s.Rows})
}
func (t *Terminal) PID() int { return t.cmd.Process.Pid }

// Wait reaps the child once; concurrent callers receive the same result.
func (t *Terminal) Wait() error { return t.wait() }

func (t *Terminal) control(fn func(int) error) error {
	raw, err := t.master.SyscallConn()
	if err != nil {
		return err
	}
	var opErr error
	if err = raw.Control(func(fd uintptr) { opErr = fn(int(fd)) }); err != nil {
		return err
	}
	return opErr
}
func (t *Terminal) ForegroundGroup() (int, error) {
	var group int
	err := t.control(func(fd int) error { var e error; group, e = unix.IoctlGetInt(fd, unix.TIOCGPGRP); return e })
	return group, err
}
func (t *Terminal) winsize() (*unix.Winsize, error) {
	var size *unix.Winsize
	err := t.control(func(fd int) error { var e error; size, e = unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ); return e })
	return size, err
}
func (t *Terminal) setWinsize(size *unix.Winsize) error {
	return t.control(func(fd int) error { return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, size) })
}

// Signal targets the foreground job, which may differ from the shell.
func (t *Terminal) Signal(name string) error {
	group, err := t.ForegroundGroup()
	if err != nil {
		return err
	}
	if group <= 1 {
		return unix.ESRCH
	}
	if name == "WINCH" {
		// Some programs ignore SIGWINCH unless the dimensions change.
		if size, err := t.winsize(); err == nil && size.Col > 1 {
			changed := *size
			changed.Col--
			if t.setWinsize(&changed) == nil {
				time.Sleep(30 * time.Millisecond)
				current, err := t.winsize()
				if err != nil || *current != changed {
					return err
				}
				return t.setWinsize(size)
			}
		}
	}
	return sys.SignalGroup(group, name)
}

func (t *Terminal) Name() string { return filepath.Base(t.cmd.Path) }
func (t *Terminal) CloseWrite() error {
	var eof byte
	err := t.control(func(fd int) error {
		attrs, err := unix.IoctlGetTermios(fd, getAttr)
		if err == nil && attrs.Lflag&unix.ICANON != 0 && attrs.Cc[unix.VEOF] != disabled {
			eof = attrs.Cc[unix.VEOF]
		}
		return err
	})
	if err == nil && eof != 0 {
		_, err = t.Write([]byte{eof})
	}
	return err
}
